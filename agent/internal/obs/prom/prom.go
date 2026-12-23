// Package prom is the agent's Prometheus client (obs.MetricStore). The
// expressions come from query.MetricQueries (names from database rows) or from
// the platform sampler (constants); this client sends them as given but never
// puts a response body, an expression or a URL into an error.
package prom

import (
	"context"
	"encoding/json"
	"math"
	"net/url"
	"sort"
	"strconv"
	"time"

	"github.com/ashis05/modulo/agent/internal/obs"
	"github.com/ashis05/modulo/agent/internal/obs/backend"
	"github.com/ashis05/modulo/contracts"
)

const (
	// MaxBody is the most one answer may weigh.
	MaxBody = 4 << 20
	// Timeout is per call.
	Timeout = 10 * time.Second
	// Concurrency is how many calls may be in flight.
	Concurrency = 4
	// MaxPoints is Prometheus's own limit per series for a range query.
	MaxPoints = 11000
	maxExpr   = 8 << 10
)

// Options tune the backend client. Zero values are the production settings.
type Options struct {
	Reconnect   func(ctx context.Context) error // see backend.SelfAttach
	Timeout     time.Duration
	MaxBody     int64
	Concurrency int
	AcquireWait time.Duration
	OpenFor     time.Duration
	Now         func() time.Time
}

// Client is the Prometheus client.
type Client struct{ b *backend.Client }

var _ obs.MetricStore = (*Client)(nil)

// New builds a client for baseURL (config.PrometheusURL, already validated).
func New(baseURL string, o Options) (*Client, error) {
	cfg := backend.Config{
		BaseURL: baseURL, Timeout: Timeout, MaxBody: MaxBody, Concurrency: Concurrency,
		Reconnect: o.Reconnect, AcquireWait: o.AcquireWait, OpenFor: o.OpenFor, Now: o.Now,
	}
	if o.Timeout > 0 {
		cfg.Timeout = o.Timeout
	}
	if o.MaxBody > 0 {
		cfg.MaxBody = o.MaxBody
	}
	if o.Concurrency > 0 {
		cfg.Concurrency = o.Concurrency
	}
	b, err := backend.New(cfg)
	if err != nil {
		return nil, err
	}
	return &Client{b: b}, nil
}

type response struct {
	Status string `json:"status"`
	Data   struct {
		ResultType string `json:"resultType"`
		Result     []struct {
			Metric map[string]string   `json:"metric"`
			Values [][]json.RawMessage `json:"values"` // matrix
			Value  []json.RawMessage   `json:"value"`  // vector
		} `json:"result"`
	} `json:"data"`
}

// QueryRange runs a range query. A missing sample is absent from Points (a gap);
// NaN and infinite samples are dropped. Series are returned in a stable order.
func (c *Client) QueryRange(ctx context.Context, q obs.MetricQuery) ([]obs.MetricSeries, error) {
	if q.Expr == "" || len(q.Expr) > maxExpr || q.Step < time.Second || !q.End.After(q.Start) ||
		int64(q.End.Sub(q.Start)/q.Step) >= MaxPoints {
		return nil, &backend.Error{Code: contracts.ObsErrBadRequest}
	}
	v := url.Values{}
	v.Set("query", q.Expr)
	v.Set("start", ftoa(q.Start))
	v.Set("end", ftoa(q.End))
	v.Set("step", strconv.FormatInt(int64(q.Step/time.Second), 10))
	return c.run(ctx, v, "/api/v1/query_range", "matrix")
}

// Query runs an instant query at time at.
func (c *Client) Query(ctx context.Context, expr string, at time.Time) ([]obs.MetricSeries, error) {
	if expr == "" || len(expr) > maxExpr {
		return nil, &backend.Error{Code: contracts.ObsErrBadRequest}
	}
	v := url.Values{}
	v.Set("query", expr)
	v.Set("time", ftoa(at))
	return c.run(ctx, v, "/api/v1/query", "vector")
}

// Ready asks Prometheus's /-/ready.
func (c *Client) Ready(ctx context.Context) error {
	_, err := c.b.Get(ctx, "/-/ready", nil)
	return err
}

func (c *Client) run(ctx context.Context, v url.Values, path, want string) ([]obs.MetricSeries, error) {
	body, err := c.b.Post(ctx, path, v)
	if err != nil {
		return nil, err
	}
	bad := &backend.Error{Code: contracts.ObsErrBackendUnavailable}
	var r response
	if json.Unmarshal(body, &r) != nil || r.Status != "success" || r.Data.ResultType != want {
		return nil, bad
	}
	out := make([]obs.MetricSeries, 0, len(r.Data.Result))
	for _, s := range r.Data.Result {
		ms := obs.MetricSeries{Labels: s.Metric}
		pairs := s.Values
		if want == "vector" && s.Value != nil {
			pairs = [][]json.RawMessage{s.Value}
		}
		for _, p := range pairs {
			pt, ok, err := point(p)
			if err != nil {
				return nil, bad
			}
			if ok {
				ms.Points = append(ms.Points, pt)
			}
		}
		out = append(out, ms)
	}
	sort.SliceStable(out, func(i, j int) bool { return labelKey(out[i].Labels) < labelKey(out[j].Labels) })
	return out, nil
}

// point parses [unix seconds (number), "value"]. ok is false for NaN and Inf.
func point(p []json.RawMessage) (obs.MetricPoint, bool, error) {
	if len(p) != 2 {
		return obs.MetricPoint{}, false, errBad
	}
	var ts float64
	var sv string
	if json.Unmarshal(p[0], &ts) != nil || json.Unmarshal(p[1], &sv) != nil {
		return obs.MetricPoint{}, false, errBad
	}
	f, err := strconv.ParseFloat(sv, 64)
	if err != nil {
		return obs.MetricPoint{}, false, errBad
	}
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return obs.MetricPoint{}, false, nil
	}
	sec, frac := math.Modf(ts)
	return obs.MetricPoint{T: time.Unix(int64(sec), int64(math.Round(frac*1e3))*1e6).UTC(), V: f}, true, nil
}

type fixedErr struct{}

func (fixedErr) Error() string { return "bad sample" }

var errBad error = fixedErr{}

func ftoa(t time.Time) string { return strconv.FormatFloat(float64(t.UnixMilli())/1e3, 'f', 3, 64) }

func labelKey(m map[string]string) string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	s := ""
	for _, k := range keys {
		s += k + "=" + m[k] + ","
	}
	return s
}
