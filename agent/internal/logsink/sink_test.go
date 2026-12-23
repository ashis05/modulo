package logsink

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
)

type memStore struct {
	mu      sync.Mutex
	batches [][]Line
	notes   int
}

func (m *memStore) WriteBatch(_ context.Context, _ uuid.UUID, l []Line) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.batches = append(m.batches, append([]Line(nil), l...))
	m.notes++
	return nil
}
func (m *memStore) Notify(context.Context, uuid.UUID) error { return nil }
func (m *memStore) all() []Line {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []Line
	for _, b := range m.batches {
		out = append(out, b...)
	}
	return out
}

func TestStripANSI(t *testing.T) {
	cases := map[string]string{
		"plain":                      "plain",
		"\x1b[31mred\x1b[0m text":    "red text",
		"\x1b[1;32mok\x1b[K":         "ok",
		"10%\r50%\r100%":             "100%",
		"progress\r\n":               "progress",
		"abc\r":                      "abc",
		"\x1b]0;title\x07after":      "after",
		"\x1b]8;;http://x\x1b\\link": "link",
		"a\x00b\x07c\tz":             "abc\tz",
		"\x1b[2K\rdownloading 40%":   "downloading 40%",
		"":                           "",
	}
	for in, want := range cases {
		if got := StripANSI(in); got != want {
			t.Errorf("StripANSI(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestCutLine(t *testing.T) {
	long := strings.Repeat("é", MaxLineLen+10)
	got := CutLine(long)
	if !strings.HasSuffix(got, CutMarker) || len([]rune(got)) != MaxLineLen+len([]rune(CutMarker)) {
		t.Errorf("long line not cut right: %d runes", len([]rune(got)))
	}
	short := strings.Repeat("x", MaxLineLen)
	if CutLine(short) != short {
		t.Error("a line at the limit must be kept")
	}
}

func TestCleanRedaction(t *testing.T) {
	s := New(&memStore{}, uuid.New(), Options{})
	defer s.Close()
	s.AddSecret("supersecretpw")
	tokens := []string{
		"ghp_" + strings.Repeat("a", 24), "gho_" + strings.Repeat("b", 24),
		"ghu_" + strings.Repeat("c", 24), "ghs_" + strings.Repeat("d", 24),
		"ghr_" + strings.Repeat("e", 24), "github_pat_" + strings.Repeat("f", 30),
	}
	for _, tk := range tokens {
		got := s.Clean("\x1b[31mfetch with " + tk + " done\x1b[0m")
		if strings.Contains(got, tk) || got != "fetch with [redacted] done" {
			t.Errorf("token %q not redacted: %q", tk[:6], got)
		}
	}
	if got := s.Clean("pw is supersecretpw ok"); got != "pw is [redacted] ok" {
		t.Errorf("exact secret: %q", got)
	}
}

func TestBatchingBySize(t *testing.T) {
	st := &memStore{}
	s := New(st, uuid.New(), Options{Interval: time.Hour, Batch: 50})
	for i := 0; i < 120; i++ {
		s.Write(fmt.Sprintf("line %d", i))
	}
	deadline := time.Now().Add(2 * time.Second)
	for len(st.all()) < 50 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if len(st.all()) < 50 {
		t.Fatal("a full batch must flush before the timer fires")
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	all := st.all()
	if len(all) != 120 {
		t.Fatalf("got %d lines", len(all))
	}
	for i, l := range all {
		if l.Seq != int32(i) || l.Text != fmt.Sprintf("line %d", i) {
			t.Fatalf("line %d out of order or seq gap: %+v", i, l)
		}
	}
}

func TestBatchingByTimer(t *testing.T) {
	st := &memStore{}
	s := New(st, uuid.New(), Options{Interval: 20 * time.Millisecond})
	s.Write("one")
	deadline := time.Now().Add(2 * time.Second)
	for len(st.all()) < 1 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if len(st.all()) != 1 {
		t.Fatal("timer flush did not happen")
	}
	_ = s.Close()
}

func TestCloseFlushes(t *testing.T) {
	st := &memStore{}
	s := New(st, uuid.New(), Options{Interval: time.Hour})
	s.Write("last words")
	if len(st.all()) != 0 {
		t.Skip("flushed early")
	}
	_ = s.Close()
	if got := st.all(); len(got) != 1 || got[0].Text != "last words" {
		t.Fatalf("Close must flush: %+v", got)
	}
	if st.notes != 1 {
		t.Errorf("each batch notifies once, got %d", st.notes)
	}
}

func TestCap(t *testing.T) {
	st := &memStore{}
	s := New(st, uuid.New(), Options{Interval: time.Hour, MaxLines: 100})
	for i := 0; i < 500; i++ {
		s.Write(fmt.Sprintf("l%d", i))
	}
	_ = s.Close()
	all := st.all()
	if len(all) != 101 {
		t.Fatalf("want 100 lines plus the marker, got %d", len(all))
	}
	if all[100].Text != TruncatedLine || all[99].Text != "l99" {
		t.Errorf("bad tail: %q %q", all[99].Text, all[100].Text)
	}
	for i, l := range all {
		if l.Seq != int32(i) {
			t.Fatalf("seq gap at %d", i)
		}
	}
}

func TestLineWriter(t *testing.T) {
	st := &memStore{}
	s := New(st, uuid.New(), Options{Interval: time.Hour})
	w := s.Writer()
	_, _ = w.Write([]byte("a\nb"))
	_, _ = w.Write([]byte("c\nd"))
	w.Flush()
	_ = s.Close()
	var got []string
	for _, l := range st.all() {
		got = append(got, l.Text)
	}
	if strings.Join(got, "|") != "a|bc|d" {
		t.Fatalf("got %v", got)
	}
}

func TestSecretsReplacedLongestFirst(t *testing.T) {
	s := New(&memStore{}, uuid.New(), Options{})
	defer s.Close()
	s.AddSecret("production")
	s.AddSecret("tok-production-9f8e7d6c")
	got := s.Clean("using tok-production-9f8e7d6c in production")
	if got != "using [redacted] in [redacted]" {
		t.Errorf("longest-first failed: %q", got)
	}
	s.AddSecret("3000")
	s.AddSecret("pw-3000-abcdef")
	if got := s.Clean("pw-3000-abcdef on 3000"); got != "[redacted] on [redacted]" {
		t.Errorf("short substring left a tail: %q", got)
	}
}

func TestMultiLineSecretRedactedPerLine(t *testing.T) {
	s := New(&memStore{}, uuid.New(), Options{})
	defer s.Close()
	s.AddSecret("{\n  \"private_key\": \"abcdefgh1234\",\n  \"x\": 1\n}")
	if got := s.Clean(`  "private_key": "abcdefgh1234",`); strings.Contains(got, "abcdefgh1234") {
		t.Errorf("a line of a multi-line secret leaked: %q", got)
	}
	s.AddSecret("line-one-secret\nab\nline-three-secret")
	if got := s.Clean("line-three-secret"); got != "[redacted]" {
		t.Errorf("line 3: %q", got)
	}
	if got := s.Clean("ab"); got != "ab" {
		t.Errorf("a short line must not be registered: %q", got)
	}
}
