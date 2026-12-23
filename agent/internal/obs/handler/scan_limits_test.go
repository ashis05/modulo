package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/ashis05/modulo/agent/internal/obs"
	"github.com/ashis05/modulo/agent/internal/obs/query"
	"github.com/ashis05/modulo/agent/internal/obs/search"
	"github.com/ashis05/modulo/contracts"
)

// panelMaxSealed and panelMaxCursor are the panel's own limits (resultkeys.ts
// MAX_SEALED_BYTES and the zod cursor length): the agent must never exceed them.
const (
	panelMaxSealed = 1 << 20
	panelMaxCursor = 2048
	sealOverhead   = 48 // a sealed box adds 48 bytes
)

func manyLines(n int, text func(i int) string) []obs.RawLine {
	var out []obs.RawLine
	for i := 0; i < n; i++ {
		out = append(out, obs.RawLine{TS: t0.Add(time.Duration(i) * time.Millisecond), Container: name, Stream: "stdout", Text: text(i)})
	}
	return out
}

// The time budget and the context are checked INSIDE a page, per line.
func TestScanTimeBudgetIsCheckedInsideAPage(t *testing.T) {
	store := &obs.FakeLogStore{Lines: manyLines(1500, func(i int) string { return fmt.Sprintf("line %d", i) })}
	rng := query.Range{Start: t0.Add(-2 * time.Hour), End: t0.Add(time.Hour)}
	lim := Limits{PageLines: 5000, ResultMax: 1 << 20, ScanLines: 40000, ScanTime: 10 * time.Second, LokiPage: 2000}
	reads := 0
	// Every clock read is one second later: 10 reads use the budget.
	now := func() time.Time { reads++; return t0.Add(2 * time.Hour).Add(time.Duration(reads) * time.Second) }
	res, err := scan(context.Background(), scanRequest{
		Store: store, Sel: selection(t, rng), Red: obs.FakeRedactor{}, Matcher: search.All(), Range: rng, Now: now, Limits: lim,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !res.ScanLimited || res.Cursor == "" || res.ScannedTo == "" {
		t.Fatalf("a single page must be cut by the time budget: limited=%v lines=%d", res.ScanLimited, len(res.Lines))
	}
	if len(res.Lines) > 50 {
		t.Fatalf("%d lines scanned after the budget ended", len(res.Lines))
	}
	// And the cursor continues where it stopped: nothing repeated, nothing lost.
	c, err := decodeCursor(res.Cursor)
	if err != nil {
		t.Fatal(err)
	}
	reads = 0
	lim.ScanTime = time.Hour
	next, err := scan(context.Background(), scanRequest{
		Store: store, Sel: selection(t, rng), Red: obs.FakeRedactor{}, Matcher: search.All(), Range: rng, Cursor: &c, Now: now, Limits: lim,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Lines)+len(next.Lines) != 1500 {
		t.Fatalf("%d + %d lines, want 1500", len(res.Lines), len(next.Lines))
	}
}

type cancelAfter struct {
	n      int
	cancel context.CancelFunc
	calls  int
}

func (c *cancelAfter) Redact(s string) string {
	c.calls++
	if c.calls == c.n {
		c.cancel()
	}
	return s
}

func TestScanStopsOnCancelInsideAPage(t *testing.T) {
	store := &obs.FakeLogStore{Lines: manyLines(1500, func(i int) string { return fmt.Sprintf("line %d", i) })}
	rng := query.Range{Start: t0.Add(-2 * time.Hour), End: t0.Add(time.Hour)}
	ctx, cancel := context.WithCancel(context.Background())
	red := &cancelAfter{n: 5, cancel: cancel}
	_, err := scan(ctx, scanRequest{
		Store: store, Sel: selection(t, rng), Red: red, Matcher: search.All(), Range: rng,
		Now: func() time.Time { return t0.Add(2 * time.Hour) }, Limits: Limits{PageLines: 5000, ResultMax: 1 << 20, ScanLines: 40000, ScanTime: time.Minute, LokiPage: 2000},
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
	if red.calls > 6 {
		t.Fatalf("%d lines were redacted after the cancel", red.calls)
	}
}

// The sealed body never goes over the panel's 1 MiB, whatever the line sizes.
func TestSealedBodyNeverExceedsThePanelLimit(t *testing.T) {
	rng := query.Range{Start: t0.Add(-2 * time.Hour), End: t0.Add(time.Hour)}
	for _, size := range []int{900, 950, 997, 1000, 1003, 1017, 2000, 3000, 3999} {
		text := strings.Repeat("x", size)
		store := &obs.FakeLogStore{Lines: manyLines(2000, func(int) string { return text })}
		lim := Limits{PageLines: 5000, ResultMax: contracts.ObsResultMaxBytes, ScanLines: 40000, ScanTime: time.Minute, LokiPage: 2000}
		res, err := scan(context.Background(), scanRequest{
			Store: store, Sel: selection(t, rng), Red: obs.FakeRedactor{}, Matcher: search.All(), Range: rng,
			Now: func() time.Time { return t0.Add(2 * time.Hour) }, Limits: lim,
		})
		if err != nil {
			t.Fatal(err)
		}
		b, _ := json.Marshal(res)
		if len(b)+sealOverhead > panelMaxSealed {
			t.Errorf("line size %d: sealed body would be %d bytes", size, len(b)+sealOverhead)
		}
		if !res.Truncated || res.Cursor == "" {
			t.Errorf("line size %d: expected a full page with a cursor", size)
		}
	}
	// JSON escaping makes a "<" six bytes long: the cut is measured on the encoded size.
	text := strings.Repeat("<", 3000)
	store := &obs.FakeLogStore{Lines: manyLines(400, func(int) string { return text })}
	res, err := scan(context.Background(), scanRequest{
		Store: store, Sel: selection(t, rng), Red: obs.FakeRedactor{}, Matcher: search.All(), Range: rng,
		Now:    func() time.Time { return t0.Add(2 * time.Hour) },
		Limits: Limits{PageLines: 5000, ResultMax: contracts.ObsResultMaxBytes, ScanLines: 40000, ScanTime: time.Minute, LokiPage: 2000},
	})
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := json.Marshal(res); len(b)+sealOverhead > panelMaxSealed {
		t.Fatalf("escaped lines: %d bytes", len(b)+sealOverhead)
	}
}

// The cursor never exceeds the panel's 2,048 characters, even with a great
// many lines at one nanosecond.
func TestCursorNeverExceedsThePanelLimit(t *testing.T) {
	rng := query.Range{Start: t0.Add(-2 * time.Hour), End: t0.Add(time.Hour)}
	var lines []obs.RawLine
	for i := 0; i < 600; i++ {
		lines = append(lines, obs.RawLine{TS: t0, Container: name, Text: fmt.Sprintf("same nanosecond %d", i)})
	}
	store := &obs.FakeLogStore{Lines: lines}
	lim := Limits{PageLines: 400, ResultMax: contracts.ObsResultMaxBytes, ScanLines: 40000, ScanTime: time.Minute, LokiPage: 2000}
	res, err := scan(context.Background(), scanRequest{
		Store: store, Sel: selection(t, rng), Red: obs.FakeRedactor{}, Matcher: search.All(), Range: rng,
		Now: func() time.Time { return t0.Add(2 * time.Hour) }, Limits: lim,
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Cursor == "" || len(res.Cursor) > panelMaxCursor {
		t.Fatalf("cursor is %d characters", len(res.Cursor))
	}
	if _, err := decodeCursor(res.Cursor); err != nil {
		t.Fatalf("our own cursor must decode: %v", err)
	}
	// The scan-limit cursor is the same shape and must fit too.
	lim.ScanLines = 300
	res, err = scan(context.Background(), scanRequest{
		Store: store, Sel: selection(t, rng), Red: obs.FakeRedactor{}, Matcher: search.All(), Range: rng,
		Now: func() time.Time { return t0.Add(2 * time.Hour) }, Limits: lim,
	})
	if err != nil || !res.ScanLimited || len(res.Cursor) > panelMaxCursor {
		t.Fatalf("%v scan_limited=%v cursor=%d", err, res.ScanLimited, len(res.Cursor))
	}
	// A cursor of the largest allowed size is accepted, a bigger one is not.
	var hs []string
	for i := 0; i < maxCursorHashes; i++ {
		hs = append(hs, fmt.Sprintf("%08x", i))
	}
	if enc := (cursor{TS: t0, Hashes: hs}).encode(); len(enc) > panelMaxCursor {
		t.Fatalf("a full cursor is %d characters", len(enc))
	}
}
