package dockerx

import (
	"bytes"
	"context"
	"encoding/binary"
	"strings"
	"testing"
	"time"
)

func frame(stream byte, ts, text string) []byte {
	payload := []byte(ts + " " + text)
	h := make([]byte, 8)
	h[0] = stream
	binary.BigEndian.PutUint32(h[4:], uint32(len(payload)))
	return append(h, payload...)
}

func collect(t *testing.T, stream []byte) []LogLine {
	t.Helper()
	out := make(chan LogLine, 1024)
	if err := splitLogStream(context.Background(), bytes.NewReader(stream), out); err != nil {
		t.Fatal(err)
	}
	close(out)
	var got []LogLine
	for l := range out {
		got = append(got, l)
	}
	return got
}

const t0 = "2026-12-09T10:00:00.000000001Z"
const t1 = "2026-12-09T10:00:00.000000002Z"
const t2 = "2026-12-09T10:00:00.000000003Z"

func TestSplitJoinsPartsOfOneLine(t *testing.T) {
	secret := "S3CR3T-value-across-the-boundary"
	long := strings.Repeat("a", 16384-10) + secret + strings.Repeat("b", 5000)
	// Docker writes the line as parts of 16384 bytes; the secret is cut in two.
	// The last part ends with the newline, as the driver writes it.
	s := bytes.Join([][]byte{frame(1, t0, long[:16384]), frame(1, t1, long[16384:]+"\n"), frame(1, t2, "next\n")}, nil)
	got := collect(t, s)
	if len(got) != 2 {
		t.Fatalf("got %d lines, want 2", len(got))
	}
	if got[0].Text != long || !strings.Contains(got[0].Text, secret) {
		t.Fatalf("the parts were not joined into one line (len %d)", len(got[0].Text))
	}
	if got[0].TS.Format(time.RFC3339Nano) != t0 {
		t.Fatalf("the line takes the first part's time, got %v", got[0].TS)
	}
	if got[1].Text != "next" || got[1].Stream != "stdout" {
		t.Fatalf("%+v", got[1])
	}
}

func TestSplitStreamsAreSeparate(t *testing.T) {
	// A partial stdout line, a whole stderr line in between, then the rest of stdout.
	s := bytes.Join([][]byte{
		frame(1, t0, "out-start-"), frame(2, t1, "err line\n"), frame(1, t2, "out-end\n"),
	}, nil)
	got := collect(t, s)
	if len(got) != 2 || got[0].Stream != "stderr" || got[0].Text != "err line" ||
		got[1].Stream != "stdout" || got[1].Text != "out-start-out-end" {
		t.Fatalf("%+v", got)
	}
}

func TestSplitMultiLineFrameCRAndFinalLineWithoutNewline(t *testing.T) {
	s := bytes.Join([][]byte{frame(1, t0, "one\r\ntwo\n\nthree"), frame(2, t1, "tail-err")}, nil)
	got := collect(t, s)
	var texts []string
	for _, l := range got {
		texts = append(texts, l.Stream+":"+l.Text)
	}
	want := []string{"stdout:one", "stdout:two", "stdout:", "stdout:three", "stderr:tail-err"}
	if strings.Join(texts, "|") != strings.Join(want, "|") {
		t.Fatalf("got %q", texts)
	}
}

func TestSplitKeepsALongLineUpToTheRawCapThenMarksIt(t *testing.T) {
	big := strings.Repeat("x", LogLineRawMax+5000)
	var parts [][]byte
	for i := 0; i < len(big); i += 16384 {
		end := min(i+16384, len(big))
		txt := big[i:end]
		if end == len(big) {
			txt += "\n"
		}
		parts = append(parts, frame(1, t0, txt))
	}
	got := collect(t, bytes.Join(parts, nil))
	if len(got) != 1 || len(got[0].Text) != LogLineRawMax || !got[0].Truncated {
		t.Fatalf("lines %d, len %d, truncated %v", len(got), len(got[0].Text), got[0].Truncated)
	}
	// A line that fits is not marked.
	got = collect(t, frame(1, t0, strings.Repeat("y", 5000)+"\n"))
	if len(got) != 1 || len(got[0].Text) != 5000 || got[0].Truncated {
		t.Fatalf("%d %v", len(got[0].Text), got[0].Truncated)
	}
}

func TestSplitStopsWithTheContextAndRejectsARawStream(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	out := make(chan LogLine) // nobody reads
	cancel()
	if err := splitLogStream(ctx, bytes.NewReader(frame(1, t0, "a\n")), out); err != nil {
		t.Fatal(err)
	}
	out2 := make(chan LogLine, 1)
	if err := splitLogStream(context.Background(), strings.NewReader("2026-12-09 plain text from a TTY\n"), out2); err == nil {
		t.Fatal("a raw stream must be refused")
	}
}

func TestSplitTimestampOnlyWhenItParses(t *testing.T) {
	ts, text := splitTimestamp([]byte(t0 + " hello world"))
	if text == nil || string(text) != "hello world" || ts.IsZero() {
		t.Fatalf("%v %q", ts, text)
	}
	ts, text = splitTimestamp([]byte("hello world and more text here"))
	if !ts.IsZero() || string(text) != "hello world and more text here" {
		t.Fatalf("%v %q", ts, text)
	}
}
