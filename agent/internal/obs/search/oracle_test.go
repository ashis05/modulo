package search_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/agent/internal/obs"
	"github.com/ashis05/modulo/agent/internal/obs/query"
	"github.com/ashis05/modulo/agent/internal/obs/redact"
	"github.com/ashis05/modulo/agent/internal/obs/search"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
)

// result is every observable of a history answer that the search oracle could
// leak through: the lines, truncated, cursor, scan_limited, scanned_to and
// behind_seconds. The scan below is a reference of the handler's scan loop
// (the handler package has the real one and repeats this test
// end to end).
type result struct {
	Lines       []string
	Truncated   bool
	Cursor      string
	ScanLimited bool
	ScannedTo   time.Time
	Behind      int
	LokiCalls   int
	LokiLimit   []int
}

const (
	pageLines = 2 // small, to exercise truncation and the cursor
	pageSize  = 3 // Loki lines per call
	scanCap   = 100
)

var (
	base = time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	name = "modulo-web-aaaaaaaa"
)

func scan(t *testing.T, store *obs.FakeLogStore, m search.Matcher, red obs.Redactor) result {
	t.Helper()
	rows := []db.ListAppContainerWindowsRow{{
		ID: uuid.MustParse("00000000-0000-4000-8000-0000aaaaaaaa"), ContainerName: pgtype.Text{String: name, Valid: true},
		Status: "live", CreatedAt: base.Add(-time.Hour),
	}}
	rng := query.Range{Start: base.Add(-30 * time.Minute), End: base.Add(30 * time.Minute)}
	sel, err := query.AppSelection(rows, rng, 30*time.Second, func(string) (bool, error) { return false, nil })
	if err != nil {
		t.Fatal(err)
	}
	var res result
	end := rng.End
	scanned := 0
	var sentCursorTS time.Time
	for {
		raw, err := store.Query(context.Background(), obs.LogQuery{Selector: sel.Selector, Start: rng.Start, End: end, Limit: pageSize, Backward: true})
		if err != nil {
			t.Fatal(err)
		}
		res.LokiCalls++
		res.LokiLimit = append(res.LokiLimit, len(raw)) // how many came back is a raw-count: must not depend on the search
		if res.LokiCalls == 1 && len(raw) > 0 {
			res.Behind = int(rng.End.Sub(raw[0].TS) / time.Second)
		}
		if len(raw) == 0 {
			return res
		}
		for _, l := range query.FilterToWindows(raw, sel.Windows) {
			scanned++
			text := red.Redact(l.Text)
			if m.Match(text) {
				if len(res.Lines) == pageLines {
					res.Truncated = true
					res.Cursor = sentCursorTS.Format(time.RFC3339Nano) + "|" + hash(res.Lines[len(res.Lines)-1])
					return res
				}
				res.Lines = append(res.Lines, text)
				sentCursorTS = l.TS
			}
			if scanned >= scanCap {
				res.ScanLimited, res.ScannedTo = true, l.TS
				return res
			}
		}
		end = raw[len(raw)-1].TS // Loki's end is exclusive: this continues strictly older
		if len(raw) < pageSize {
			return res
		}
	}
}

func hash(s string) string { h := sha256.Sum256([]byte(s)); return hex.EncodeToString(h[:4]) }

func lines(texts ...string) []obs.RawLine {
	var out []obs.RawLine
	for i, tx := range texts {
		out = append(out, obs.RawLine{TS: base.Add(-time.Duration(len(texts)-i) * time.Second), Container: name, Stream: "stdout", Text: tx})
	}
	return out
}

const secret = "hunter2-S3cr3t-Value"

func TestSearchOracleEveryObservableIsIndependentOfRawText(t *testing.T) {
	red := redact.New([]string{secret})
	withSecret := lines(
		"boot ok",
		"db password="+secret+" connected",
		"request GET /a",
		"token "+secret+" refreshed",
		"request GET /b",
		"auth="+secret,
		"done",
	)
	// The same visible text, with raw lines of other lengths (the secret replaced
	// by a longer value that redacts to the same marker).
	longer := red2("a-much-longer-secret-value-0123456789-abcdefghijklmnopqrstuvwxyz")
	otherLen := make([]obs.RawLine, len(withSecret))
	for i, l := range withSecret {
		otherLen[i] = l
		otherLen[i].Text = strings.ReplaceAll(l.Text, secret, longer.value)
	}

	run := func(raw []obs.RawLine, r obs.Redactor, search_ string) result {
		store := &obs.FakeLogStore{Lines: raw}
		m := search.All()
		if search_ != "" {
			var err error
			if m, err = search.New(search_, false); err != nil {
				t.Fatal(err)
			}
		}
		return scan(t, store, m, r)
	}

	// 1. A prefix of the secret versus a string that is in neither the raw nor
	//    the redacted text: nothing matches either way and every observable agrees.
	a := run(withSecret, red, "hunter2-S3cr")
	b := run(withSecret, red, "zzzz-not-there")
	if !same(a, b) {
		t.Fatalf("prefix of secret vs absent string differ:\n%+v\n%+v", a, b)
	}
	if len(a.Lines) != 0 {
		t.Fatalf("a hidden value matched: %q", a.Lines)
	}
	// 2. Searching a piece of the secret gives what the redacted lines show: none.
	if c := run(withSecret, red, secret); len(c.Lines) != 0 || !same(c, b) {
		t.Fatalf("full secret differs: %+v", c)
	}
	// 3. Raw lines of different length with the same redacted text: identical, with
	//    the marker as the search too (it is visible text).
	for _, s := range []string{"[redacted]", "request", "GET /"} {
		x := run(withSecret, red, s)
		y := run(otherLen, longer.r, s)
		if !same(x, y) {
			t.Fatalf("search %q: raw length changed the answer:\n%+v\n%+v", s, x, y)
		}
	}
	// 4. Searches that match no visible line make the same Loki calls, whatever
	//    they are made of (a hidden value, a prefix of it, or plain absent text).
	ref := run(withSecret, red, "zzzz-not-there")
	for _, s := range []string{"hunter2", secret, "S3cr3t-Value", "3cr3t"} {
		got := run(withSecret, red, s)
		if got.LokiCalls != ref.LokiCalls || !equalInts(got.LokiLimit, ref.LokiLimit) {
			t.Fatalf("search %q changed the Loki calls: %d vs %d", s, got.LokiCalls, ref.LokiCalls)
		}
	}
	// 5. The search "[redacted]" finds exactly the lines that had a secret, which is
	//    what reading the page shows anyway.
	if got := run(withSecret, red, "[redacted]"); !got.Truncated || len(got.Lines) != pageLines {
		t.Fatalf("%+v", got)
	}
}

type redactor struct {
	value string
	r     obs.Redactor
}

func red2(v string) redactor { return redactor{value: v, r: redact.New([]string{v})} }

func same(a, b result) bool {
	return strings.Join(a.Lines, "\x00") == strings.Join(b.Lines, "\x00") &&
		a.Truncated == b.Truncated && a.Cursor == b.Cursor && a.ScanLimited == b.ScanLimited &&
		a.ScannedTo.Equal(b.ScannedTo) && a.Behind == b.Behind && a.LokiCalls == b.LokiCalls &&
		equalInts(a.LokiLimit, b.LokiLimit)
}

func equalInts(a, b []int) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// A log-capture test: everything this package family logs goes through a logger
// the test can read; nothing in the pipeline logs at all, and the errors the
// pieces return never carry a line, a value or the search text.
func TestNothingLogsOrReturnsText(t *testing.T) {
	var buf bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	defer slog.SetDefault(old)

	raw := lines("hello "+secret, "other")
	red := redact.New([]string{secret})
	m, err := search.New("hello", false)
	if err != nil {
		t.Fatal(err)
	}
	scan(t, &obs.FakeLogStore{Lines: raw}, m, red)
	// Failures: the fixed errors never contain what they were given.
	_, e1 := search.New("bad\n"+secret, false)
	_, e2 := query.AppSelection([]db.ListAppContainerWindowsRow{{ContainerName: pgtype.Text{String: "BAD " + secret, Valid: true}}},
		query.Range{Start: base.Add(-time.Hour), End: base}, time.Second, nil)
	for _, e := range []error{e1, e2} {
		if e == nil || strings.Contains(e.Error(), secret) || strings.Contains(e.Error(), "hello") {
			t.Fatalf("error carries text: %v", e)
		}
	}
	if out := buf.String(); strings.Contains(out, secret) || strings.Contains(out, "hello") || out != "" {
		t.Fatalf("something was logged: %q", out)
	}
}
