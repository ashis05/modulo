package dockerx

import (
	"bytes"
	"context"
	"io"
	"strings"
	"testing"
	"time"
)

const t3 = "2026-12-09T10:00:00.000000004Z"

// play does what FollowLogs does: the finite read (tail pieces), then the follow
// stream, returning every line sent.
func play(t *testing.T, snapshot []frameData, tail int, follow []byte, now func() time.Time) []LogLine {
	t.Helper()
	st := &streamState{now: now}
	st.window(snapshot, tail)
	var out []LogLine
	send := func(l LogLine) bool { out = append(out, l); return true }
	if tail > 0 {
		for _, f := range snapshot {
			st.feedFrame(f.stream, f.payload, f.over, send)
		}
	}
	st.endSnapshot()
	// FollowLogs asks the daemon for logs since the newest piece seen.
	if err := st.read(context.Background(), bytes.NewReader(follow), send); err != nil {
		t.Fatal(err)
	}
	return out
}

// A line over 16 KB that is still being written when a tail opens: its later
// parts carry the first part's timestamp. They must neither show as text that
// starts mid-line nor glue the next line onto the first part.
func TestLineStillBeingWrittenWhenTheTailOpensIsDroppedNotGlued(t *testing.T) {
	first := strings.Repeat("a", 16384)
	snapshot := []frameData{fd(1, t0, "before\n"), fd(1, t1, first)} // the first part of L, no newline yet
	follow := append(frame(1, t1, strings.Repeat("b", 16384)), frame(1, t1, "THE-END-OF-L\n")...)
	follow = append(follow, frame(1, t2, "next line\n")...)
	got := texts(play(t, snapshot, 5, follow, nil))
	want := []string{"stdout:before", "stdout:next line"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestLineStillBeingWrittenWithTailZero(t *testing.T) {
	snapshot := []frameData{fd(1, t1, strings.Repeat("a", 16384))}
	follow := append(frame(1, t1, "END-OF-L\n"), frame(1, t2, "next line\n")...)
	got := texts(play(t, snapshot, 0, follow, nil))
	if strings.Join(got, "|") != "stdout:next line" {
		t.Fatalf("got %q", got)
	}
}

// The other stream is not affected, and a complete last line is not dropped.
func TestCompleteLastLineAndOtherStreamAreKept(t *testing.T) {
	snapshot := []frameData{fd(1, t0, "complete\n"), fd(2, t1, strings.Repeat("e", 16384))}
	follow := append(frame(2, t1, "end of err\n"), frame(1, t2, "new out\n")...)
	got := texts(play(t, snapshot, 5, follow, nil))
	want := "stdout:complete|stdout:new out"
	if strings.Join(got, "|") != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

// A repeat of the finite read (same or older timestamps) is skipped during the
// replay window, and a clock that stepped back is not silenced after it.
// stepReader serves chunks and runs a hook before each one after the first.
type stepReader struct {
	chunks [][]byte
	before func(i int)
	i      int
	cur    *bytes.Reader
}

func (r *stepReader) Read(p []byte) (int, error) {
	for r.cur == nil || r.cur.Len() == 0 {
		if r.i >= len(r.chunks) {
			return 0, io.EOF
		}
		if r.i > 0 {
			r.before(r.i)
		}
		r.cur = bytes.NewReader(r.chunks[r.i])
		r.i++
	}
	return r.cur.Read(p)
}

func TestBackwardClockStepSilencesATailOnlyForTheReplayWindow(t *testing.T) {
	clock := time.Unix(5000, 0)
	st := &streamState{now: func() time.Time { return clock }}
	st.after = mustTime(t, t2) // the newest piece of the finite read
	st.newest = st.after
	var got []string
	send := func(l LogLine) bool { got = append(got, l.Text); return true }
	r := &stepReader{
		chunks: [][]byte{frame(1, t1, "repeat\n"), frame(1, t0, "inside the window\n"), frame(1, t0, "after the clock step\n"), frame(1, t0, "next line\n")},
		before: func(i int) {
			if i == 2 {
				clock = clock.Add(replayWindow + time.Second)
			}
		},
	}
	if err := st.read(context.Background(), r, send); err != nil {
		t.Fatal(err)
	}
	// Repeats inside the window are skipped; once it has passed, an older
	// timestamp (the clock went back) costs ONE line on the stream (it could be the
	// continuation of a line whose start was not seen), then lines flow again.
	if strings.Join(got, "|") != "next line" {
		t.Fatalf("got %q", got)
	}
}

func mustTime(t *testing.T, s string) time.Time {
	t.Helper()
	ts, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		t.Fatal(err)
	}
	return ts.UTC()
}

func frameAt(stream byte, sec int, text string) frameData {
	ts := time.Date(2026, 12, 9, 1, 0, sec, 0, time.UTC).Format(time.RFC3339Nano)
	return frameData{stream: stream, payload: []byte(ts + " " + text)}
}

func followBytes(fs ...frameData) []byte {
	var out []byte
	for _, f := range fs {
		out = append(out, frame(f.stream, string(f.payload[:bytes.IndexByte(f.payload, ' ')]), string(f.payload[bytes.IndexByte(f.payload, ' ')+1:]))...)
	}
	return out
}

// Case A: a stdout line over 16 KB with a stderr line logged between its parts.
// The part after the stderr line must not come out as a line of its own.
func TestInterleavedStderrDoesNotMakeAContinuationALine(t *testing.T) {
	p1, e, p2 := frameAt(1, 1, "long SEC"), frameAt(2, 2, "stderr line\n"), frameAt(1, 1, "RET rest\n")
	got := texts(play(t, []frameData{p1, e}, 100, followBytes(e, p2), nil))
	for _, g := range got {
		if strings.Contains(g, "RET") || strings.Contains(g, "long") {
			t.Fatalf("a piece of the long line was shown: %q", got)
		}
	}
}

// Case B: the first part is older than the window, a newer stderr line arrives,
// then the second part (dated like the first). It is dropped up to its newline.
func TestContinuationAfterANewerOtherStreamLineIsDropped(t *testing.T) {
	e := frameAt(2, 2, "stderr\n")
	p2 := frameAt(1, 1, "RET rest\n")
	newer := frameAt(2, 3, "newer\n")
	next := frameAt(1, 4, "next stdout\n")
	got := texts(play(t, []frameData{e, e}, 1, followBytes(e, newer, p2, next), nil))
	for _, g := range got {
		if strings.Contains(g, "RET") {
			t.Fatalf("a continuation was shown as a line: %q", got)
		}
	}
	if !strings.Contains(strings.Join(got, "|"), "stdout:next stdout") || !strings.Contains(strings.Join(got, "|"), "stderr:newer") {
		t.Fatalf("lines after it must flow: %q", got)
	}
}

// A re-follow with `since`: the first frame of a stream dated before since is
// dropped up to its newline.
func TestReFollowFirstOldFrameIsDropped(t *testing.T) {
	st := &streamState{newest: mustTime(t, t2)}
	var got []string
	send := func(l LogLine) bool { got = append(got, l.Text); return true }
	in := append(frame(1, t0, "RET rest\n"), frame(1, t3, "fresh\n")...)
	if err := st.read(context.Background(), bytes.NewReader(in), send); err != nil {
		t.Fatal(err)
	}
	if strings.Join(got, "|") != "fresh" {
		t.Fatalf("got %q", got)
	}
}
