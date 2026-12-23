//go:build integration

package dockerx_test

import (
	"fmt"
	"math/rand/v2"
	"strings"
	"testing"
	"time"
)

func tailName(kind string) string {
	return fmt.Sprintf("tailtest-%s-%06x", kind, rand.IntN(1<<24))
}

// Against a real container. Docker's --tail counts 16 KB parts, not lines.
// The container prints "start", one line of 69,556 bytes (five parts) with a
// 36-character secret across byte 65,536 (the boundary of parts 4 and 5), then
// "end1" and "end2": eight messages. A window that begins at part 4 or 5 must
// not show the end of that long line as if it were a line.
func TestFollowLogsTailNeverStartsInTheMiddleOfALongLine(t *testing.T) {
	d, ctx := obsDocker(t)
	name := tailName("tail")
	script := `printf 'start\n'; head -c 65520 /dev/zero | tr '\0' a; printf 'SECRETSECRETSECRETSECRETSECRETSECRET'; head -c 4000 /dev/zero | tr '\0' b; printf '\nend1\nend2\n'`
	obsRun(t, ctx, d, name, script, 32, nil, nil)
	waitExit(t, ctx, d, name)

	texts := func(tail int) []string {
		lines, errs := d.FollowLogs(ctx, name, time.Time{}, tail)
		var out []string
		for _, l := range drain(t, lines, errs) {
			out = append(out, l.Text)
		}
		return out
	}
	for _, tail := range []int{1, 2, 3, 4, 5} {
		got := texts(tail)
		for _, g := range got {
			if strings.Contains(g, "SECRET") || (len(g) > 100 && g != strings.Repeat("a", len(g))) {
				t.Fatalf("tail %d: a piece of the long line (len %d) was shown as a line", tail, len(g))
			}
		}
		if len(got) == 0 || got[len(got)-1] != "end2" {
			t.Fatalf("tail %d: %q", tail, got)
		}
		if len(got) > tail {
			t.Fatalf("tail %d gave %d lines", tail, len(got))
		}
	}
	if got := texts(3); len(got) != 2 || got[0] != "end1" || got[1] != "end2" {
		t.Fatalf("tail 3 (a window that starts in the long line): %q", got)
	}
	// 20 asked of 8 messages: the whole log, the long line joined whole.
	all := texts(20)
	if len(all) != 4 || all[0] != "start" || !strings.Contains(all[1], "SECRETSECRETSECRETSECRETSECRETSECRET") || len(all[1]) != 69556 {
		t.Fatalf("tail 20: %d lines, long line %d bytes", len(all), len(all[1]))
	}
	// Exactly the log's messages asked for: the real start is dropped with the first piece (harmless).
	if got := texts(7); len(got) != 3 || got[0] != all[1] {
		t.Fatalf("tail 7: %d lines", len(got))
	}
}

// The finite read and the follow after it join up: no line twice, none missing.
func TestFollowLogsTailThenFollowHasNoGapAndNoRepeat(t *testing.T) {
	d, ctx := obsDocker(t)
	name := tailName("join")
	obsRun(t, ctx, d, name, `for i in 1 2 3; do echo a$i; done; sleep 3; for i in 4 5 6; do echo a$i; done`, 32, nil, nil)
	time.Sleep(1200 * time.Millisecond)
	lines, errs := d.FollowLogs(ctx, name, time.Time{}, 2)
	var got []string
	for _, l := range drain(t, lines, errs) {
		got = append(got, l.Text)
	}
	if strings.Join(got, ",") != "a2,a3,a4,a5,a6" {
		t.Fatalf("got %q", got)
	}
}

// The since path: a time that is a line's own start gives that line and what
// follows, never the end of an earlier one.
func TestFollowLogsSinceAtALineStartBeginsAtALine(t *testing.T) {
	d, ctx := obsDocker(t)
	name := tailName("since")
	obsRun(t, ctx, d, name, `head -c 40000 /dev/zero | tr '\0' x; printf '\nsecond\nthird\n'`, 32, nil, nil)
	waitExit(t, ctx, d, name)
	lines, errs := d.FollowLogs(ctx, name, time.Time{}, -1)
	all := drain(t, lines, errs)
	if len(all) != 3 {
		t.Fatalf("%d lines", len(all))
	}
	lines, errs = d.FollowLogs(ctx, name, all[1].TS, -1)
	got := drain(t, lines, errs)
	if len(got) != 2 || got[0].Text != "second" || got[1].Text != "third" {
		t.Fatalf("since the second line: %d lines, first %q", len(got), got[0].Text)
	}
}
