package cloudflare

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/ashis05/modulo/agent/internal/config"
)

// DefaultBaseURL is Cloudflare's API root.
const DefaultBaseURL = "https://api.cloudflare.com/client/v4"

const (
	requestTimeout = 10 * time.Second
	maxAttempts    = 3 // GET only
	maxBodyBytes   = 4 << 20
	maxRetryAfter  = 5 * time.Second
)

// Options configure a Client. The zero value is the production setup.
type Options struct {
	// BaseURL overrides DefaultBaseURL (tests).
	BaseURL string
	// FallbackOrigin is the CNAME target shown to Mode 1 customers
	// (CF_FALLBACK_ORIGIN). Cloudflare's response does not carry it.
	FallbackOrigin string
	// HTTPClient overrides the default 10 s client (tests).
	HTTPClient *http.Client
	// Sleep replaces the wait between retries (tests).
	Sleep func(context.Context, time.Duration)
}

// Client is the real Cloudflare API, bound to one token. It implements API.
type Client struct {
	base     string
	token    config.Secret
	fallback string
	hc       *http.Client
	sleep    func(context.Context, time.Duration)
}

var _ API = (*Client)(nil)

// New builds a client for one token.
func New(token config.Secret, o Options) *Client {
	c := &Client{base: strings.TrimRight(o.BaseURL, "/"), token: token, fallback: o.FallbackOrigin, hc: o.HTTPClient, sleep: o.Sleep}
	if c.base == "" {
		c.base = DefaultBaseURL
	}
	if c.hc == nil {
		c.hc = &http.Client{Timeout: requestTimeout}
	}
	if c.sleep == nil {
		c.sleep = func(ctx context.Context, d time.Duration) {
			t := time.NewTimer(d)
			defer t.Stop()
			select {
			case <-ctx.Done():
			case <-t.C:
			}
		}
	}
	return c
}

// NewFactory returns a Factory that builds real clients with the options.
func NewFactory(o Options) Factory {
	return func(token config.Secret) API { return New(token, o) }
}

// CFError is one entry of Cloudflare's errors array.
type CFError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// APIError is a failed call. It carries the method, a route template with the
// ids replaced by {id}, the HTTP status and Cloudflare's own error codes and
// messages. It never carries a header, the token, a query string, the real
// path ids or a request body.
type APIError struct {
	Method string
	Route  string
	Status int
	Errors []CFError
	kind   error
	after  string // Retry-After header, for the backoff only
}

func (e *APIError) Error() string {
	var b strings.Builder
	fmt.Fprintf(&b, "cloudflare: %s %s", e.Method, e.Route)
	if e.Status != 0 {
		fmt.Fprintf(&b, ": HTTP %d", e.Status)
	}
	for _, c := range e.Errors {
		fmt.Fprintf(&b, " [%d] %s", c.Code, c.Message)
	}
	return b.String()
}

// Unwrap returns the sentinel (ErrNotFound, ErrUnauthorized, ...) when one applies.
func (e *APIError) Unwrap() error { return e.kind }

// codeDuplicateHostname is Cloudflare's code for a duplicate custom hostname.
// It could not be confirmed without a token, so the match is tolerant
// and HTTP 409 maps to ErrConflict as well.
const codeDuplicateHostname = 1406

type envelope struct {
	Success    bool            `json:"success"`
	Errors     []CFError       `json:"errors"`
	Result     json.RawMessage `json:"result"`
	ResultInfo struct {
		Page       int `json:"page"`
		PerPage    int `json:"per_page"`
		Count      int `json:"count"`
		TotalCount int `json:"total_count"`
		TotalPages int `json:"total_pages"`
	} `json:"result_info"`
}

// call runs one API request. tmpl holds %s for every path id; the ids are
// path-escaped into the real path and shown as {id} in errors. body, when
// non-nil, is sent as JSON. Only GET is retried (429, 5xx, transport errors).
func (c *Client) call(ctx context.Context, method, tmpl string, ids []string, query url.Values, body any) (envelope, error) {
	route := strings.ReplaceAll(tmpl, "%s", "{id}")
	esc := make([]any, len(ids))
	for i, id := range ids {
		esc[i] = url.PathEscape(id)
	}
	full := c.base + fmt.Sprintf(tmpl, esc...)
	if len(query) > 0 {
		full += "?" + query.Encode()
	}
	var payload []byte
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return envelope{}, fmt.Errorf("cloudflare: %s %s: encode request: %w", method, route, err)
		}
		payload = b
	}
	attempts := 1
	if method == http.MethodGet {
		attempts = maxAttempts
	}
	var lastErr error
	for n := 0; n < attempts; n++ {
		if n > 0 {
			c.sleep(ctx, backoff(n, lastErr))
		}
		if err := ctx.Err(); err != nil {
			return envelope{}, fmt.Errorf("cloudflare: %s %s: %w", method, route, err)
		}
		env, retry, err := c.once(ctx, method, route, full, payload)
		if err == nil {
			return env, nil
		}
		lastErr = err
		if !retry {
			break
		}
	}
	return envelope{}, lastErr
}

// once makes one HTTP request. The bool says whether a GET may retry it.
func (c *Client) once(ctx context.Context, method, route, full string, payload []byte) (envelope, bool, error) {
	var rd io.Reader
	if payload != nil {
		rd = bytes.NewReader(payload)
	}
	req, err := http.NewRequestWithContext(ctx, method, full, rd)
	if err != nil {
		return envelope{}, false, &APIError{Method: method, Route: route}
	}
	req.Header.Set("Authorization", "Bearer "+c.token.Value())
	req.Header.Set("Accept", "application/json")
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return envelope{}, false, fmt.Errorf("cloudflare: %s %s: %w", method, route, ctx.Err())
		}
		// A *url.Error holds the full URL (ids and query). Keep only the cause.
		cause := err
		var ue *url.Error
		if errors.As(err, &ue) {
			cause = ue.Err
		}
		return envelope{}, true, fmt.Errorf("cloudflare: %s %s: request failed: %s", method, route, c.scrub(cause.Error()))
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxBodyBytes))
	if err != nil {
		return envelope{}, true, fmt.Errorf("cloudflare: %s %s: read response: %s", method, route, c.scrub(err.Error()))
	}
	var env envelope
	jsonErr := json.Unmarshal(raw, &env)
	if resp.StatusCode >= 200 && resp.StatusCode < 300 && jsonErr == nil && env.Success {
		return env, false, nil
	}
	ae := &APIError{Method: method, Route: route, Status: resp.StatusCode, after: resp.Header.Get("Retry-After")}
	if jsonErr == nil {
		for _, e := range env.Errors {
			e.Message = c.scrub(e.Message)
			if len(e.Message) > 300 {
				e.Message = e.Message[:300]
			}
			ae.Errors = append(ae.Errors, e)
		}
	}
	switch resp.StatusCode {
	case http.StatusUnauthorized, http.StatusForbidden:
		ae.kind = ErrUnauthorized
	case http.StatusNotFound:
		ae.kind = ErrNotFound
	case http.StatusTooManyRequests:
		ae.kind = ErrRateLimited
	case http.StatusConflict:
		ae.kind = ErrConflict
	}
	for _, e := range ae.Errors {
		if e.Code == codeDuplicateHostname || duplicateCodes[e.Code] {
			ae.kind = ErrConflict
		}
	}
	return envelope{}, resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500, ae
}

func backoff(n int, last error) time.Duration {
	var ae *APIError
	if errors.As(last, &ae) && ae.after != "" {
		if s, err := strconv.Atoi(ae.after); err == nil && s >= 0 {
			return min(time.Duration(s)*time.Second, maxRetryAfter)
		}
	}
	base := 200 * time.Millisecond << (n - 1)
	return base + time.Duration(rand.Int64N(int64(base)/2+1))
}

// scrub removes the token from text that came from outside.
func (c *Client) scrub(s string) string {
	if t := c.token.Value(); t != "" {
		s = strings.ReplaceAll(s, t, "[redacted]")
	}
	return strings.ReplaceAll(s, "Bearer", "[redacted]")
}

// decodeResult decodes env.Result into out.
func decodeResult(method, tmpl string, env envelope, out any) error {
	if err := json.Unmarshal(env.Result, out); err != nil {
		return fmt.Errorf("cloudflare: %s %s: unexpected result shape: %w", method, strings.ReplaceAll(tmpl, "%s", "{id}"), err)
	}
	return nil
}
