package handler

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/agent/internal/obs"
	"github.com/ashis05/modulo/agent/internal/obs/query"
	"github.com/ashis05/modulo/agent/internal/obs/redact"
	"github.com/ashis05/modulo/agent/internal/obs/search"
	"github.com/ashis05/modulo/contracts"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
)

var (
	t0   = time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	name = "modulo-web-aaaaaaaa"
)

func selection(t *testing.T, rng query.Range) query.Selection {
	t.Helper()
	rows := []db.ListAppContainerWindowsRow{{
		ID: uuid.MustParse("00000000-0000-4000-8000-0000aaaaaaaa"), ContainerName: pgtype.Text{String: name, Valid: true},
		Status: "live", CreatedAt: t0.Add(-3 * time.Hour),
	}}
	sel, err := query.AppSelection(rows, rng, 30*time.Second, func(string) (bool, error) { return false, nil })
	if err != nil {
		t.Fatal(err)
	}
	return sel
}

func rawLines(base time.Time, step time.Duration, texts ...string) []obs.RawLine {
	var out []obs.RawLine
	for i, tx := range texts {
		out = append(out, obs.RawLine{TS: base.Add(time.Duration(i) * step), Container: name, Stream: "stdout", Text: tx})
	}
	return out
}

func smallLimits() Limits {
	return Limits{PageLines: 4, ResultMax: 1 << 20, ScanLines: 1000, ScanTime: time.Minute, LokiPage: 3}
}

func texts(r contracts.ObsLogsResult) []string {
	var out []string
	for _, l := range r.Lines {
		out = append(out, l.Text)
	}
	return out
}

func run(t *testing.T, store obs.LogStore, m search.Matcher, red obs.Redactor, lim Limits, cur *cursor) contracts.ObsLogsResult {
	t.Helper()
	rng := query.Range{Start: t0.Add(-2 * time.Hour), End: t0.Add(time.Hour)}
	res, err := scan(context.Background(), scanRequest{
		Store: store, Sel: selection(t, rng), Red: red, Matcher: m, Range: rng, Cursor: cur,
		Now: func() time.Time { return t0.Add(time.Hour) }, Limits: lim,
	})
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func TestHistoryLinesHaveNoStream(t *testing.T) {
	store := &obs.FakeLogStore{Lines: rawLines(t0, time.Second, "a", "b")}
	store.Lines[0].Stream = "stderr"
	res := run(t, store, search.All(), obs.FakeRedactor{}, smallLimits(), nil)
	if len(res.Lines) != 2 {
		t.Fatalf("%v", res.Lines)
	}
	for _, l := range res.Lines {
		if l.Stream != "" {
			t.Fatalf("history must not claim a stream, got %q", l.Stream)
		}
	}
}

// Walking pages with the cursor returns every line exactly once, even when
// several lines share a nanosecond across a Loki page boundary and a result page boundary.
func TestPagingAtEqualTimestampsNeitherRepeatsNorLoses(t *testing.T) {
	var want []string
	var lines []obs.RawLine
	for i := 0; i < 25; i++ {
		ts := t0.Add(time.Duration(i/2) * time.Second) // two lines per equal timestamp
		tx := fmt.Sprintf("line-%02d", i)
		lines = append(lines, obs.RawLine{TS: ts, Container: name, Stream: "stdout", Text: tx})
		want = append(want, tx)
	}
	// Two identical lines at one timestamp must both come back.
	lines = append(lines, obs.RawLine{TS: t0, Container: name, Text: "dup"}, obs.RawLine{TS: t0, Container: name, Text: "dup"})
	want = append(want, "dup", "dup")
	store := &obs.FakeLogStore{Lines: lines}
	var got []string
	var cur *cursor
	for pages := 0; ; pages++ {
		if pages > 50 {
			t.Fatal("paging does not end")
		}
		lim := smallLimits()
		lim.LokiPage = 5 // the same-nanosecond group (4 lines at t0) must fit one Loki page
		res := run(t, store, search.All(), obs.FakeRedactor{}, lim, cur)
		got = append(got, texts(res)...)
		if res.Cursor == "" {
			break
		}
		c, err := decodeCursor(res.Cursor)
		if err != nil {
			t.Fatal(err)
		}
		cur = &c
	}
	if len(got) != len(want) {
		t.Fatalf("got %d lines, want %d: %v", len(got), len(want), got)
	}
	count := map[string]int{}
	for _, g := range got {
		count[g]++
	}
	for _, w := range want {
		if count[w] == 0 {
			t.Fatalf("lost %q", w)
		}
	}
	if count["dup"] != 2 {
		t.Fatalf("dup: %d", count["dup"])
	}
	for k, n := range count {
		if k != "dup" && n != 1 {
			t.Fatalf("%q repeated %d times", k, n)
		}
	}
}

func TestOnePageOfSameNanosecondDoesNotLoop(t *testing.T) {
	var lines []obs.RawLine
	for i := 0; i < 10; i++ {
		lines = append(lines, obs.RawLine{TS: t0, Container: name, Text: fmt.Sprintf("same-%d", i)})
	}
	store := &obs.FakeLogStore{Lines: lines}
	lim := smallLimits()
	lim.PageLines = 100
	done := make(chan contracts.ObsLogsResult, 1)
	go func() { done <- run(t, store, search.All(), obs.FakeRedactor{}, lim, nil) }()
	select {
	case res := <-done:
		if len(res.Lines) < 3 {
			t.Fatalf("%d lines", len(res.Lines))
		}
	case <-time.After(5 * time.Second):
		t.Fatal("scan looped")
	}
}

func TestTruncatedByLinesAndByBytes(t *testing.T) {
	store := &obs.FakeLogStore{Lines: rawLines(t0, time.Second, "1", "2", "3", "4", "5", "6")}
	res := run(t, store, search.All(), obs.FakeRedactor{}, smallLimits(), nil)
	if !res.Truncated || len(res.Lines) != 4 || res.Cursor == "" {
		t.Fatalf("%+v", res)
	}
	// By bytes: three 4 KB lines against a 10 KB cap.
	big := strings.Repeat("x", 4000)
	store = &obs.FakeLogStore{Lines: rawLines(t0, time.Second, big, big, big, big)}
	lim := smallLimits()
	lim.ResultMax, lim.PageLines = 10_000+resultReserve, 100 // 10 KB for the lines
	res = run(t, store, search.All(), obs.FakeRedactor{}, lim, nil)
	if !res.Truncated || len(res.Lines) != 2 || res.Cursor == "" {
		t.Fatalf("bytes: truncated=%v lines=%d", res.Truncated, len(res.Lines))
	}
	// The cap is on redacted text: a raw line far over the cut is cut first.
	huge := strings.Repeat("y", 100_000)
	store = &obs.FakeLogStore{Lines: rawLines(t0, time.Second, huge, huge, huge)}
	lim = smallLimits()
	lim.ResultMax = 1 << 20
	res = run(t, store, search.All(), redact.New(nil), lim, nil)
	if res.Truncated || len(res.Lines) != 3 || len(res.Lines[0].Text) > contracts.ObsLineMaxBytes {
		t.Fatalf("cut: truncated=%v lines=%d", res.Truncated, len(res.Lines))
	}
}

func TestScanCapLimitsAndGivesACursorToContinue(t *testing.T) {
	var texts []string
	for i := 0; i < 20; i++ {
		texts = append(texts, fmt.Sprintf("noise-%d", i))
	}
	store := &obs.FakeLogStore{Lines: rawLines(t0, time.Second, texts...)}
	lim := smallLimits()
	lim.ScanLines, lim.PageLines = 8, 100
	m, _ := search.New("noise-1", false)
	res := run(t, store, m, obs.FakeRedactor{}, lim, nil)
	if !res.ScanLimited || res.ScannedTo == "" || res.Cursor == "" || res.Truncated {
		t.Fatalf("%+v", res)
	}
	c, err := decodeCursor(res.Cursor)
	if err != nil {
		t.Fatal(err)
	}
	// Continue: the next scan starts older than what was scanned and ends.
	next := run(t, store, m, obs.FakeRedactor{}, lim, &c)
	for _, l := range next.Lines {
		for _, p := range res.Lines {
			if l.Text == p.Text {
				t.Fatalf("repeated %q", l.Text)
			}
		}
	}
}

func TestScanTimeCap(t *testing.T) {
	now := t0.Add(time.Hour)
	store := &obs.FakeLogStore{Lines: rawLines(t0, time.Second, "a", "b", "c", "d", "e", "f", "g")}
	rng := query.Range{Start: t0.Add(-2 * time.Hour), End: t0.Add(time.Hour)}
	lim := smallLimits()
	lim.ScanTime = 12 * time.Second
	calls := 0
	res, err := scan(context.Background(), scanRequest{
		Store: store, Sel: selection(t, rng), Red: obs.FakeRedactor{}, Matcher: search.All(), Range: rng,
		// every clock read advances 20 s: the second call is over budget
		Now: func() time.Time { calls++; return now.Add(time.Duration(calls) * 20 * time.Second) }, Limits: lim,
	})
	if err != nil || !res.ScanLimited || res.Cursor == "" {
		t.Fatalf("%+v %v", res, err)
	}
}

func TestCursorRejectsGarbage(t *testing.T) {
	good := cursor{TS: t0, Hashes: []string{"deadbeef"}}.encode()
	if _, err := decodeCursor(good); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"", "!!", "e30", strings.Repeat("A", maxCursorLen+1), cursor{TS: t0, Hashes: []string{"zz"}}.encode()} {
		if _, err := decodeCursor(bad); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
}

// Container and window filtering still holds when the fake server misbehaves.
func TestOtherContainersAndOutOfWindowLinesNeverAppear(t *testing.T) {
	lines := rawLines(t0, time.Second, "mine")
	lines = append(lines, obs.HostileLines("modulo-other-12345678", t0)...)
	lines = append(lines, obs.RawLine{TS: t0.Add(-5 * time.Hour), Container: name, Text: "before-the-deployment"})
	store := &obs.FakeLogStore{Lines: lines, ReturnUnselected: true}
	lim := smallLimits()
	lim.LokiPage = 100
	res := run(t, store, search.All(), obs.FakeRedactor{}, lim, nil)
	if len(res.Lines) != 1 || res.Lines[0].Text != "mine" || res.Lines[0].Deployment != "aaaaaaaa" {
		t.Fatalf("%+v", res.Lines)
	}
}

// ---- the search oracle ----

const secret = "hunter2-S3cr3t-Value"

type observed struct {
	Lines                  string
	Truncated, ScanLimited bool
	Cursor, ScannedTo      string
	Behind                 int
	Calls                  int
	Limits                 string
}

func observe(t *testing.T, raw []obs.RawLine, red obs.Redactor, searchText string) observed {
	t.Helper()
	store := &obs.FakeLogStore{Lines: raw}
	m := search.All()
	if searchText != "" {
		var err error
		if m, err = search.New(searchText, false); err != nil {
			t.Fatal(err)
		}
	}
	rng := query.Range{Start: t0.Add(-2 * time.Hour), End: t0.Add(time.Hour)}
	res, err := scan(context.Background(), scanRequest{
		Store: store, Sel: selection(t, rng), Red: red, Matcher: m, Range: rng,
		Now: func() time.Time { return t0.Add(time.Hour) }, Limits: Limits{PageLines: 2, ResultMax: 1 << 20, ScanLines: 100, ScanTime: time.Minute, LokiPage: 3}, Behind: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	o := observed{Lines: strings.Join(texts(res), "\x00"), Truncated: res.Truncated, ScanLimited: res.ScanLimited, Cursor: res.Cursor, ScannedTo: res.ScannedTo, Calls: len(store.Calls)}
	if res.BehindSeconds != nil {
		o.Behind = *res.BehindSeconds
	}
	for _, c := range store.Calls {
		o.Limits += fmt.Sprintf("%d:%s-%s;", c.Limit, c.Start.Format(time.RFC3339Nano), c.End.Format(time.RFC3339Nano))
	}
	return o
}

func TestSearchOracleIndependentOfRawText(t *testing.T) {
	red := redact.New([]string{secret})
	mk := func(sec string) []obs.RawLine {
		return rawLines(t0.Add(-time.Minute), time.Second,
			"boot ok", "db password="+sec+" connected", "request GET /a", "token "+sec+" refreshed", "request GET /b", "auth="+sec, "done")
	}
	longer := "a-much-longer-secret-value-0123456789-abcdefghijklmnopqrstuvwxyz"
	redLonger := redact.New([]string{longer})

	absent := observe(t, mk(secret), red, "zzzz-not-there")
	for _, s := range []string{"hunter2-S3cr", "hunter2", secret, "3cr3t"} {
		if got := observe(t, mk(secret), red, s); got != absent {
			t.Fatalf("search %q changed an observable:\n%+v\n%+v", s, got, absent)
		}
	}
	// Raw text of other lengths with the same redacted text: identical, for searches
	// that find text (the marker and visible words).
	for _, s := range []string{"[redacted]", "request", "GET /"} {
		a := observe(t, mk(secret), red, s)
		b := observe(t, mk(longer), redLonger, s)
		if a != b {
			t.Fatalf("search %q: raw length changed the answer:\n%+v\n%+v", s, a, b)
		}
	}
}
