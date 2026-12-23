// Package loki is the agent's Loki client (obs.LogStore). It sends only
// selectors that query.ValidSelector accepts (constants plus validated container
// names: no user text, no search), reads at most 8 MiB per answer, and returns
// errors that are fixed codes only.
package loki

import (
	"context"
	"encoding/json"
	"net/url"
	"sort"
	"strconv"
	"time"

	"github.com/ashis05/modulo/agent/internal/obs"
	"github.com/ashis05/modulo/agent/internal/obs/backend"
	"github.com/ashis05/modulo/agent/internal/obs/query"
	"github.com/ashis05/modulo/contracts"
)

const (
	// MaxLimit is Loki's own cap (max_entries_limit_per_query).
	MaxLimit = 5000
	// MaxBody is the most one answer may weigh.
	MaxBody = 8 << 20
	// Timeout is per call.
	Timeout = 20 * time.Second
	// Concurrency is how many calls may be in flight.
	Concurrency = 2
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

// Client is the Loki client.
type Client struct{ b *backend.Client }

var _ obs.LogStore = (*Client)(nil)

// New builds a client for baseURL (config.LokiURL, already validated).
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
			Stream map[string]string   `json:"stream"`
			Values [][]json.RawMessage `json:"values"`
		} `json:"result"`
	} `json:"data"`
}

// Query runs one range query. Entries are returned in time order, newest first
// when q.Backward, at most q.Limit, every one inside [q.Start, q.End) (the
// client checks that itself as well as Loki). The container is Loki's own label.
func (c *Client) Query(ctx context.Context, q obs.LogQuery) ([]obs.RawLine, error) {
	if !query.ValidSelector(q.Selector) || q.Limit < 1 || q.Limit > MaxLimit || !q.End.After(q.Start) {
		return nil, &backend.Error{Code: contracts.ObsErrBadRequest}
	}
	dir := "forward"
	if q.Backward {
		dir = "backward"
	}
	v := url.Values{}
	v.Set("query", q.Selector)
	v.Set("start", strconv.FormatInt(q.Start.UnixNano(), 10))
	v.Set("end", strconv.FormatInt(q.End.UnixNano(), 10))
	v.Set("limit", strconv.Itoa(q.Limit))
	v.Set("direction", dir)
	body, err := c.b.Post(ctx, "/loki/api/v1/query_range", v)
	if err != nil {
		return nil, err
	}
	var r response
	if json.Unmarshal(body, &r) != nil || r.Status != "success" || r.Data.ResultType != "streams" {
		return nil, &backend.Error{Code: contracts.ObsErrBackendUnavailable}
	}
	var out []obs.RawLine
	for _, s := range r.Data.Result {
		stream := "stdout"
		if s.Stream["stream"] == "stderr" {
			stream = "stderr"
		}
		for _, val := range s.Values {
			if len(val) < 2 {
				return nil, &backend.Error{Code: contracts.ObsErrBackendUnavailable}
			}
			var tsStr, text string
			if json.Unmarshal(val[0], &tsStr) != nil || json.Unmarshal(val[1], &text) != nil {
				return nil, &backend.Error{Code: contracts.ObsErrBackendUnavailable}
			}
			ns, err := strconv.ParseInt(tsStr, 10, 64)
			if err != nil {
				return nil, &backend.Error{Code: contracts.ObsErrBackendUnavailable}
			}
			ts := time.Unix(0, ns).UTC()
			if ts.Before(q.Start) || !ts.Before(q.End) {
				continue
			}
			out = append(out, obs.RawLine{TS: ts, Container: s.Stream["container"], Stream: stream, Text: text})
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		if q.Backward {
			return out[i].TS.After(out[j].TS)
		}
		return out[i].TS.Before(out[j].TS)
	})
	if len(out) > q.Limit {
		out = out[:q.Limit]
	}
	return out, nil
}

// Ready asks Loki's /ready.
func (c *Client) Ready(ctx context.Context) error {
	_, err := c.b.Get(ctx, "/ready", nil)
	return err
}
