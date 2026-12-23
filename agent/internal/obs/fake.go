package obs

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/ashis05/modulo/agent/internal/secrets"
)

// ErrFake is the default injected failure.
var ErrFake = errors.New("fake backend failure")

// FakeLogStore is an in-memory Loki. It answers like the real one: only entries
// of the containers named in the selector, start inclusive, end EXCLUSIVE, at
// most Limit (and never more than 5000). ReturnUnselected makes it misbehave on
// purpose and also return other containers' lines, so a test can prove the
// agent's own filter holds. Hostile data goes in Lines.
type FakeLogStore struct {
	mu sync.Mutex

	Lines []RawLine // every entry the "server" holds, any container, any order
	Err   error     // returned by every call when set
	// Latency delays each call (it honours ctx).
	Latency time.Duration
	// ReturnUnselected makes Query ignore the selector's container list.
	ReturnUnselected bool
	// Calls records every query, selector included (never any search text: there is none).
	Calls []LogQuery
	// NotReady makes Ready fail.
	NotReady bool
}

var _ LogStore = (*FakeLogStore)(nil)

var selectorContainers = regexp.MustCompile(`container=~?"([^"]*)"`)

// SelectorContainers extracts the container names a selector asks for. A fake
// parser for tests; the real selector is built and checked in obs/query.
func SelectorContainers(selector string) []string {
	m := selectorContainers.FindStringSubmatch(selector)
	if m == nil {
		return nil
	}
	return strings.Split(m[1], "|")
}

func (f *FakeLogStore) Query(ctx context.Context, q LogQuery) ([]RawLine, error) {
	f.mu.Lock()
	f.Calls = append(f.Calls, q)
	err, lat := f.Err, f.Latency
	lines := append([]RawLine(nil), f.Lines...)
	f.mu.Unlock()
	if err != nil {
		return nil, err
	}
	if lat > 0 {
		select {
		case <-time.After(lat):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	names := map[string]bool{}
	for _, n := range SelectorContainers(q.Selector) {
		names[n] = true
	}
	var out []RawLine
	for _, l := range lines {
		if !f.ReturnUnselected && !names[l.Container] {
			continue
		}
		if l.TS.Before(q.Start) || !l.TS.Before(q.End) {
			continue
		}
		out = append(out, l)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if q.Backward {
			return out[i].TS.After(out[j].TS)
		}
		return out[i].TS.Before(out[j].TS)
	})
	limit := q.Limit
	if limit <= 0 || limit > 5000 {
		limit = 5000
	}
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (f *FakeLogStore) Ready(context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.Err != nil {
		return f.Err
	}
	if f.NotReady {
		return ErrFake
	}
	return nil
}

// HostileLines returns lines a malicious app could print, for isolation tests:
// text that looks like labels, like another app's selector and like JSON. They
// belong to container, so a correct filter keeps them as plain text.
func HostileLines(container string, at time.Time) []RawLine {
	texts := []string{
		`{container="modulo-other-12345678"} stack="lab"`,
		`{"container":"modulo-agent-1","job":"docker","host":"testhost"}`,
		`level=error container=modulo-db-1 stream=stderr`,
		"\x1b[31mred\x1b[0m <script>alert(1)</script>",
		`container=~".+"`,
	}
	out := make([]RawLine, 0, len(texts))
	for i, t := range texts {
		out = append(out, RawLine{TS: at.Add(time.Duration(i) * time.Millisecond), Container: container, Stream: "stdout", Text: t})
	}
	return out
}

// FakeMetricStore is an in-memory Prometheus. Func answers every query; without
// it the answers are empty. Calls record the expressions (they hold only names
// that come from the database).
type FakeMetricStore struct {
	mu sync.Mutex

	Func func(q MetricQuery) ([]MetricSeries, error)
	Err  error
	// Latency delays each call (it honours ctx).
	Latency time.Duration
	Calls   []MetricQuery
}

var _ MetricStore = (*FakeMetricStore)(nil)

func (f *FakeMetricStore) wait(ctx context.Context) error {
	f.mu.Lock()
	lat, err := f.Latency, f.Err
	f.mu.Unlock()
	if err != nil {
		return err
	}
	if lat > 0 {
		select {
		case <-time.After(lat):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

func (f *FakeMetricStore) QueryRange(ctx context.Context, q MetricQuery) ([]MetricSeries, error) {
	f.mu.Lock()
	f.Calls = append(f.Calls, q)
	fn := f.Func
	f.mu.Unlock()
	if err := f.wait(ctx); err != nil {
		return nil, err
	}
	if fn == nil {
		return nil, nil
	}
	return fn(q)
}

func (f *FakeMetricStore) Query(ctx context.Context, expr string, at time.Time) ([]MetricSeries, error) {
	f.mu.Lock()
	f.Calls = append(f.Calls, MetricQuery{Expr: expr, Start: at, End: at})
	fn := f.Func
	f.mu.Unlock()
	if err := f.wait(ctx); err != nil {
		return nil, err
	}
	if fn == nil {
		return nil, nil
	}
	return fn(MetricQuery{Expr: expr, Start: at, End: at})
}

func (f *FakeMetricStore) Ready(context.Context) error { return f.wait(context.Background()) }

// FakeSealer uses real sealed boxes (the agent's own scheme) with a throwaway
// agent keypair, so a test can prove only the right key opens a result.
type FakeSealer struct {
	Keys *secrets.Keypair
}

var _ Sealer = (*FakeSealer)(nil)

// NewFakeSealer makes a keypair in dir (a test's TempDir).
func NewFakeSealer(dir string) (*FakeSealer, error) {
	k, err := secrets.LoadOrCreate(dir)
	if err != nil {
		return nil, fmt.Errorf("fake sealer: %w", err)
	}
	return &FakeSealer{Keys: k}, nil
}

// SealInput is what the panel does: seal a request's input to the agent's key.
func (f *FakeSealer) SealInput(plain []byte) ([]byte, string, error) {
	b, err := secrets.Seal(f.Keys.Public(), plain)
	return b, f.Keys.KeyID, err
}

func (f *FakeSealer) OpenInput(sealed []byte, keyID string) ([]byte, error) {
	if keyID != "" && keyID != f.Keys.KeyID {
		return nil, secrets.ErrWrongKey
	}
	return f.Keys.Open(sealed)
}

func (f *FakeSealer) SealTo(publicKey []byte, plain []byte) ([]byte, error) {
	return secrets.Seal(publicKey, plain)
}

// FakeRedactor replaces each exact value with [redacted], longest first. It
// stands in for the real redactor (obs/redact); it does not split multi-line values.
type FakeRedactor struct{ Values []string }

var _ Redactor = FakeRedactor{}

func (r FakeRedactor) Redact(line string) string {
	vals := append([]string(nil), r.Values...)
	sort.Slice(vals, func(i, j int) bool { return len(vals[i]) > len(vals[j]) })
	for _, v := range vals {
		if len(v) >= 4 { // contracts.ObsMinSecretChars
			line = strings.ReplaceAll(line, v, "[redacted]")
		}
	}
	return line
}
