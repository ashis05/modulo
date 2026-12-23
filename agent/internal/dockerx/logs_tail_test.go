package dockerx

import (
	"strings"
	"testing"
	"time"
)

// feedWindow plays what FollowLogs does with the finite read of tail+1 pieces.
func feedWindow(t *testing.T, frames []frameData, tail int) []LogLine {
	t.Helper()
	st := &streamState{}
	st.window(frames, tail)
	var out []LogLine
	send := func(l LogLine) bool { out = append(out, l); return true }
	if tail > 0 {
		for _, f := range frames {
			if !st.feedFrame(f.stream, f.payload, f.over, send) {
				t.Fatal("stopped")
			}
		}
	}
	for i := 1; i <= 2; i++ {
		st.asm[i].flush(streamName(i), send)
	}
	return out
}

func fd(stream byte, ts, text string) frameData {
	return frameData{stream: stream, payload: []byte(ts + " " + text)}
}

func texts(ls []LogLine) []string {
	var out []string
	for _, l := range ls {
		out = append(out, l.Stream+":"+l.Text)
	}
	return out
}

// The daemon's --tail counts 16 KB parts. The window below starts in the
// middle of a long line whose secret is cut in two: the end of that line must not
// be shown as if it were a line.
func TestTailWindowStartingMidLineDropsTheEndOfThatLine(t *testing.T) {
	half := "S3CR3T-TAIL-HALF"
	frames := []frameData{
		fd(1, t0, strings.Repeat("a", 16384)),         // L, part 4 (the start of the secret is in part 3, outside the window)
		fd(1, t1, half+strings.Repeat("b", 100)+"\n"), // L, the last part
		fd(1, t2, "end1\n"),
		fd(1, "2026-12-09T10:00:00.000000004Z", "end2\n"),
	}
	got := feedWindow(t, frames, 3) // asked for 3 lines, the daemon returned 4 pieces
	if len(got) != 2 || got[0].Text != "end1" || got[1].Text != "end2" {
		t.Fatalf("got %q", texts(got))
	}
	for _, l := range got {
		if strings.Contains(l.Text, half) {
			t.Fatalf("half a secret was shown: %q", l.Text)
		}
	}
}

func TestTailWindowDropsTheFirstPieceOnEachStream(t *testing.T) {
	frames := []frameData{
		fd(2, t0, "err-end-of-a-long-line\n"),
		fd(1, t1, "out-middle-part-no-newline"),
		fd(1, t2, "out-last-part\n"),
		fd(1, "2026-12-09T10:00:00.000000004Z", "whole one\n"),
	}
	got := feedWindow(t, frames, 3)
	if len(got) != 1 || got[0].Text != "whole one" {
		t.Fatalf("got %q", texts(got))
	}
}

func TestTailWindowWithFewerPiecesIsTheWholeLog(t *testing.T) {
	frames := []frameData{fd(1, t0, "first\n"), fd(1, t1, "second\n")}
	got := feedWindow(t, frames, 5)
	if len(got) != 2 || got[0].Text != "first" {
		t.Fatalf("the start of the log is a real line start: %q", texts(got))
	}
}

func TestTailZeroSkipsOnlyALineInProgress(t *testing.T) {
	st := &streamState{}
	st.window([]frameData{fd(1, t0, "half of a line with no newline")}, 0)
	if !st.drop[1] || st.after.IsZero() {
		t.Fatalf("a line in progress must be skipped to its end: drop=%v after=%v", st.drop, st.after)
	}
	st = &streamState{}
	st.window([]frameData{fd(1, t0, "complete\n")}, 0)
	if st.drop[1] || st.drop[2] {
		t.Fatal("a complete last line leaves nothing to skip")
	}
	if want, _ := time.Parse(time.RFC3339Nano, t0); !st.after.Equal(want) {
		t.Fatalf("after = %v", st.after)
	}
}
