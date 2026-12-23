package deploy

import (
	"context"
	"strings"
	"sync"
	"testing"

	"github.com/ashis05/modulo/agent/internal/logsink"
	"github.com/google/uuid"
)

type collectSink struct{ lines []string }

func (c *collectSink) Write(l string) { c.lines = append(c.lines, l) }

func TestReleaseWriterSplitsLines(t *testing.T) {
	var c collectSink
	w := newReleaseWriter(&c)
	_, _ = w.Write([]byte("one\ntwo\nthr"))
	_, _ = w.Write([]byte("ee\n\nfour\r\nfive"))
	if len(c.lines) != 5 {
		t.Fatalf("before close: %q", c.lines)
	}
	_ = w.Close()
	want := []string{"one", "two", "three", "", "four", "five"}
	if strings.Join(c.lines, "|") != strings.Join(want, "|") {
		t.Fatalf("lines = %q, want %q", c.lines, want)
	}
}

func TestReleaseWriterNoTrailingEmptyLine(t *testing.T) {
	var c collectSink
	w := newReleaseWriter(&c)
	_, _ = w.Write([]byte("a\n"))
	_ = w.Close()
	if len(c.lines) != 1 || c.lines[0] != "a" {
		t.Fatalf("lines = %q", c.lines)
	}
}

func TestReleaseWriterOverlongLineIsCutAndRestDropped(t *testing.T) {
	var c collectSink
	w := newReleaseWriter(&c)
	long := strings.Repeat("x", maxReleasePartial+10)
	_, _ = w.Write([]byte(long))
	_, _ = w.Write([]byte(strings.Repeat("y", 1000)))
	_, _ = w.Write([]byte("yy\nnext\n"))
	if len(c.lines) != 2 || len(c.lines[0]) <= maxReleasePartial || c.lines[1] != "next" {
		t.Fatalf("lines = %d (%d bytes first)", len(c.lines), len(c.lines[0]))
	}
}

type memStore struct {
	mu    sync.Mutex
	lines []logsink.Line
}

func (m *memStore) WriteBatch(_ context.Context, _ uuid.UUID, l []logsink.Line) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.lines = append(m.lines, l...)
	return nil
}
func (m *memStore) Notify(context.Context, uuid.UUID) error { return nil }

// A secret split across two writes is redacted, because the sink only ever
// sees whole lines.
func TestReleaseWriterRedactsASecretSplitAcrossWrites(t *testing.T) {
	st := &memStore{}
	sink := logsink.New(st, uuid.New(), logsink.Options{})
	sink.AddSecret("hunter2-super-secret")
	w := newReleaseWriter(sink)
	_, _ = w.Write([]byte("password is hunter2-su"))
	_, _ = w.Write([]byte("per-secret ok\nsecond hunter2-super"))
	_, _ = w.Write([]byte("-secret"))
	_ = w.Close()
	if err := sink.Close(); err != nil {
		t.Fatal(err)
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if len(st.lines) != 2 {
		t.Fatalf("lines = %+v", st.lines)
	}
	for _, l := range st.lines {
		if strings.Contains(l.Text, "hunter2") || !strings.Contains(l.Text, logsink.Replacement) {
			t.Fatalf("line not redacted: %q", l.Text)
		}
	}
}
