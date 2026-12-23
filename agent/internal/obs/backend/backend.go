// Package backend is the guarded HTTP client shared by the Loki and Prometheus
// clients. The two backends have no authentication and hold every service's
// data, so the client is deliberately narrow:
//
//   - one fixed base URL (plain http, one host label, no userinfo, no path);
//   - no redirects, no proxy from the environment;
//   - a timeout on every call and a bounded body read;
//   - a circuit breaker (3 consecutive failures open it for 30 s) and a limit on
//     concurrent calls;
//   - one reconnect to the monitoring network when a connection cannot be made;
//   - errors that are only fixed codes: never a response body, a query, a URL or
//     any log text.
package backend

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/ashis05/modulo/contracts"
)

// Error is a failure with a fixed code from contracts (ObsErr*). Its text is the
// code and nothing else.
type Error struct{ Code string }

func (e *Error) Error() string { return e.Code }

func fail(code string) error { return &Error{Code: code} }

// Code returns the fixed code of err: the code of an *Error, otherwise
// backend_unavailable. A cancelled or expired caller context is the caller's
// own business: use errors.Is(err, context.Canceled) before calling Code.
func Code(err error) string {
	var e *Error
	if errors.As(err, &e) {
		return e.Code
	}
	return contracts.ObsErrBackendUnavailable
}

// Config configures one backend.
type Config struct {
	BaseURL     string
	Timeout     time.Duration // per call, body included
	MaxBody     int64         // bytes of response read; more is too_large
	Concurrency int           // calls at once
	// AcquireWait is how long a call waits for a free slot before busy (default Timeout).
	AcquireWait time.Duration
	// FailureLimit consecutive failures open the breaker for OpenFor (3 and 30 s).
	FailureLimit int
	OpenFor      time.Duration
	// Reconnect joins the monitoring network again; it is tried once per call
	// when the connection itself fails. Nil: no retry.
	Reconnect func(ctx context.Context) error
	// RoundTripper replaces the transport (tests only). It never gets a proxy.
	RoundTripper http.RoundTripper
	Now          func() time.Time
}

// Client is safe for concurrent use.
type Client struct {
	base    *url.URL
	hc      *http.Client
	cfg     Config
	slots   chan struct{}
	breaker *breaker
}

// New validates the config and builds a Client.
func New(cfg Config) (*Client, error) {
	u, err := url.Parse(cfg.BaseURL)
	if err != nil || u.Scheme != "http" || u.Host == "" || u.User != nil ||
		(u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
		return nil, errors.New("obs backend: base URL must be plain http://host[:port]")
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = 10 * time.Second
	}
	if cfg.MaxBody <= 0 {
		cfg.MaxBody = 4 << 20
	}
	if cfg.Concurrency <= 0 {
		cfg.Concurrency = 1
	}
	if cfg.AcquireWait <= 0 {
		cfg.AcquireWait = cfg.Timeout
	}
	if cfg.FailureLimit <= 0 {
		cfg.FailureLimit = 3
	}
	if cfg.OpenFor <= 0 {
		cfg.OpenFor = 30 * time.Second
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	rt := cfg.RoundTripper
	if rt == nil {
		rt = &http.Transport{
			Proxy:                 nil, // never from the environment
			DialContext:           (&net.Dialer{Timeout: 3 * time.Second}).DialContext,
			MaxIdleConnsPerHost:   cfg.Concurrency,
			IdleConnTimeout:       30 * time.Second,
			ResponseHeaderTimeout: cfg.Timeout,
			DisableCompression:    false,
		}
	}
	return &Client{
		base: &url.URL{Scheme: u.Scheme, Host: u.Host},
		hc: &http.Client{
			Transport:     rt,
			Timeout:       cfg.Timeout,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		cfg:     cfg,
		slots:   make(chan struct{}, cfg.Concurrency),
		breaker: &breaker{limit: cfg.FailureLimit, openFor: cfg.OpenFor, now: cfg.Now},
	}, nil
}

// Get sends a GET to path with the given query values; Post sends them as a
// form body (for long queries). Both return the body, at most MaxBody bytes.
func (c *Client) Get(ctx context.Context, path string, q url.Values) ([]byte, error) {
	return c.do(ctx, http.MethodGet, path, q)
}

// Post sends q as an application/x-www-form-urlencoded body.
func (c *Client) Post(ctx context.Context, path string, q url.Values) ([]byte, error) {
	return c.do(ctx, http.MethodPost, path, q)
}

func (c *Client) do(ctx context.Context, method, path string, q url.Values) ([]byte, error) {
	if !c.breaker.allow() {
		return nil, fail(contracts.ObsErrBackendUnavailable)
	}
	if err := c.acquire(ctx); err != nil {
		c.breaker.release() // a probe that never ran must not wedge the half-open state
		return nil, err
	}
	defer func() { <-c.slots }()

	body, status, err := c.once(ctx, method, path, q)
	if err != nil && isConnectError(err) && c.cfg.Reconnect != nil && ctx.Err() == nil {
		if rerr := c.cfg.Reconnect(ctx); rerr == nil {
			body, status, err = c.once(ctx, method, path, q)
		}
	}
	if ctx.Err() != nil {
		c.breaker.release()
		return nil, ctx.Err() // the caller gave up: not the backend's fault
	}
	switch {
	case err != nil:
		var be *Error
		if errors.As(err, &be) && be.Code == contracts.ObsErrTooLarge {
			c.breaker.record(true) // it answered
			return nil, be
		}
		c.breaker.record(false)
		return nil, fail(contracts.ObsErrBackendUnavailable)
	case status >= 500 || status == http.StatusTooManyRequests:
		c.breaker.record(false)
		return nil, fail(contracts.ObsErrBackendUnavailable)
	case status < 200 || status > 299:
		c.breaker.record(true) // a refusal of our request, not an outage
		return nil, fail(contracts.ObsErrBadRequest)
	}
	c.breaker.record(true)
	return body, nil
}

func (c *Client) once(ctx context.Context, method, path string, q url.Values) ([]byte, int, error) {
	u := *c.base
	u.Path = path
	var rd io.Reader
	if method == http.MethodGet {
		u.RawQuery = q.Encode()
	} else {
		rd = strings.NewReader(q.Encode())
	}
	ctx, cancel := context.WithTimeout(ctx, c.cfg.Timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, u.String(), rd)
	if err != nil {
		return nil, 0, err
	}
	if rd != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	req.Header.Set("Accept", "application/json")
	resp, err := c.hc.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, c.cfg.MaxBody+1))
	if err != nil {
		return nil, resp.StatusCode, err
	}
	if int64(len(b)) > c.cfg.MaxBody {
		return nil, resp.StatusCode, fail(contracts.ObsErrTooLarge)
	}
	return b, resp.StatusCode, nil
}

func (c *Client) acquire(ctx context.Context) error {
	select {
	case c.slots <- struct{}{}:
		return nil
	default:
	}
	t := time.NewTimer(c.cfg.AcquireWait)
	defer t.Stop()
	select {
	case c.slots <- struct{}{}:
		return nil
	case <-t.C:
		return fail(contracts.ObsErrBusy)
	case <-ctx.Done():
		return ctx.Err()
	}
}

// isConnectError reports a failure to reach the backend at all (DNS, refused,
// unreachable), the case where joining the monitoring network may help.
func isConnectError(err error) bool {
	var dns *net.DNSError
	if errors.As(err, &dns) {
		return true
	}
	var op *net.OpError
	return errors.As(err, &op) && op.Op == "dial"
}

// breaker opens after limit consecutive failures and stays open for openFor;
// then ONE probe call is let through (half-open): success closes it, failure
// opens it again.
type breaker struct {
	mu      sync.Mutex
	limit   int
	openFor time.Duration
	now     func() time.Time

	fails     int
	openUntil time.Time
	probing   bool
}

func (b *breaker) allow() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.openUntil.IsZero() {
		return true
	}
	if b.now().Before(b.openUntil) || b.probing {
		return false
	}
	b.probing = true
	return true
}

// release gives back a probe slot that made no call.
func (b *breaker) release() {
	b.mu.Lock()
	b.probing = false
	b.mu.Unlock()
}

func (b *breaker) record(ok bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if ok {
		b.fails, b.openUntil, b.probing = 0, time.Time{}, false
		return
	}
	b.fails++
	if b.probing || b.fails >= b.limit {
		b.openUntil = b.now().Add(b.openFor)
		b.probing = false
	}
}

// Open reports whether the breaker is open right now (for the health note).
func (c *Client) Open() bool {
	c.breaker.mu.Lock()
	defer c.breaker.mu.Unlock()
	return !c.breaker.openUntil.IsZero() && c.breaker.now().Before(c.breaker.openUntil)
}

// Connector is the part of dockerx the self-attach needs.
type Connector interface {
	ConnectNetwork(ctx context.Context, containerName, networkName string) error
}

// SelfAttach returns a Reconnect function that joins the agent's own container
// to the monitoring network (an "already connected" answer is success inside
// ConnectNetwork). self empty means the container's own id, which Docker sets
// as the hostname.
func SelfAttach(c Connector, self, network string) func(context.Context) error {
	if self == "" {
		self, _ = os.Hostname()
	}
	return func(ctx context.Context) error {
		if self == "" || network == "" {
			return errors.New("obs backend: no self container to attach")
		}
		return c.ConnectNetwork(ctx, self, network)
	}
}
