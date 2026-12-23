package handler

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/ashis05/modulo/agent/internal/obs"
	"github.com/ashis05/modulo/agent/internal/obs/redact"
	"github.com/ashis05/modulo/agent/internal/obs/search"
)

// What Alloy v1.21.3 and Loki 3.7.9 do with a container printing one 40 000-byte
// line: Alloy stores a line that Docker split into 16 KB parts as ONE Loki entry
// with the parts joined byte for byte. There is no timestamp, space or newline at
// byte 16 384 or 32 768. So History needs no
// marker stripping: these tests pin that a secret across a 16 KB boundary of
// such an entry is hidden by the existing whole-entry redaction, and that the
// search cannot find it.

const (
	part  = 16384
	chunk = 1000
)

// fillerSecret is a second value to hide. The filler of a long line is made of
// it so that redaction shrinks the line below the 4 KB cut: then anything that
// redaction missed would be visible in the answer.
var fillerSecret = strings.Repeat("FILLER-VALUE-", 77)[:chunk]

// lineWith builds a raw entry of total bytes with sec starting at byte start.
// Before start the line is whole copies of fillerSecret and x padding; after
// the secret the same. Every byte of it is ASCII unless sec is not.
func lineWith(t *testing.T, total, start int, sec string) string {
	t.Helper()
	if start+len(sec) > total {
		t.Fatalf("secret does not fit: %d+%d > %d", start, len(sec), total)
	}
	fill := func(n int) string {
		whole := n / chunk
		return strings.Repeat(fillerSecret, whole) + strings.Repeat("x", n-whole*chunk)
	}
	line := fill(start) + sec + fill(total-start-len(sec))
	if len(line) != total {
		t.Fatalf("built %d bytes, want %d", len(line), total)
	}
	return line
}

func TestHistoryHidesASecretAtA16KBBoundaryOfAnAlloyEntry(t *testing.T) {
	const sec = "BoundarySecret-Zq8vK3mXp1"
	red := redact.New([]string{sec, fillerSecret})
	l := len(sec)
	cases := []struct {
		name         string
		total, start int
	}{
		{"ends exactly at 16384", 40000, part - l},
		{"starts exactly at 16384", 40000, part},
		{"spans 16384", 40000, part - 10},
		{"spans 16384 by one byte", 40000, part - l + 1},
		{"starts one byte before 16384", 40000, part - 1},
		{"ends exactly at 32768", 40000, 2*part - l},
		{"starts exactly at 32768", 40000, 2 * part},
		{"spans 32768", 40000, 2*part - 10},
		{"at the very end of the line", 40000, 40000 - l},
		{"at the very start of the line", 40000, 0},
		{"line of exactly 16384 bytes", part, part - l},
		{"line of 16385 bytes", part + 1, part + 1 - l},
		{"short line, no boundary", 3000, 1500},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			line := lineWith(t, c.total, c.start, sec)
			store := &obs.FakeLogStore{Lines: rawLines(t0, 0, line)}
			res := run(t, store, search.All(), red, smallLimits(), nil)
			got := texts(res)
			if len(got) != 1 {
				t.Fatalf("lines: %d", len(got))
			}
			for _, frag := range []string{"Boundary", "Secret", "Zq8", "vK3", "mXp1", "FILLER"} {
				if strings.Contains(got[0], frag) {
					t.Fatalf("%q is visible: %.200q", frag, got[0])
				}
			}
			if !strings.Contains(got[0], redact.Marker) {
				t.Fatalf("nothing was redacted: %.200q", got[0])
			}
			if strings.Contains(got[0], redact.CutMarker) {
				t.Fatalf("redaction did not shrink the line below the cut, the test proves nothing: %d bytes", len(got[0]))
			}
		})
	}
}

// A user's own text that looks like a Docker timestamp is shown as written:
// nothing is stripped from an entry.
func TestHistoryLeavesTimestampLookingUserTextAlone(t *testing.T) {
	const sec = "BoundarySecret-Zq8vK3mXp1"
	ts := "2026-12-09T12:00:00.123456789Z "
	red := redact.New([]string{sec, fillerSecret})
	// The user text sits where Docker's marker would be if there were one: it
	// starts 5 bytes before 16384 and 5 bytes before 32768. The secret follows
	// right behind each, so a stripper that edits "timestamps" would show here.
	x := func(n int) string { return strings.Repeat("x", n) }
	f := func(n int) string { return strings.Repeat(fillerSecret, n) }
	line := f(16) + x(part-5-16*chunk) + ts // ts ends at part-5+len(ts)
	gap := 2*part - 5 - len(line) - len(sec)
	line += sec + f(gap/chunk) + x(gap%chunk)
	line += ts + sec + f(5)
	if line[part-5:part-5+len(ts)] != ts || line[2*part-5:2*part-5+len(ts)] != ts {
		t.Fatal("test line not laid out as intended")
	}
	res := run(t, &obs.FakeLogStore{Lines: rawLines(t0, 0, line)}, search.All(), red, smallLimits(), nil)
	got := texts(res)
	if len(got) != 1 || strings.Count(got[0], ts) != 2 {
		t.Fatalf("user text was edited: %q", got)
	}
	if strings.Contains(got[0], "Boundary") || strings.Count(got[0], redact.Marker) < 2 {
		t.Fatalf("%.300q", got)
	}
}

// A secret with a multi-byte character, whole on one side of the boundary or
// with the character wholly across it, is hidden. (A character cut in two by the
// boundary reaches us as U+FFFD and is not matchable.)
func TestHistoryHidesASecretWithMultiByteCharactersAtTheBoundary(t *testing.T) {
	const sec = "Sécret-€uro-ünï-Zq8vK3"
	red := redact.New([]string{sec, fillerSecret})
	for name, start := range map[string]int{
		"ends at 16384":             part - len(sec),
		"starts at 16384":           part,
		"spans 16384":               part - 12,
		"spans 32768":               2*part - 12,
		"multi-byte start at 16384": part - len("Sécret-"),
	} {
		t.Run(name, func(t *testing.T) {
			line := lineWith(t, 40000, start, sec)
			if !utf8.ValidString(line) {
				t.Fatal("test line is not valid UTF-8")
			}
			res := run(t, &obs.FakeLogStore{Lines: rawLines(t0, 0, line)}, search.All(), red, smallLimits(), nil)
			got := texts(res)
			if len(got) != 1 || !utf8.ValidString(got[0]) {
				t.Fatalf("%.200q", got)
			}
			for _, frag := range []string{"cret", "uro", "ünï", "Zq8"} {
				if strings.Contains(got[0], frag) {
					t.Fatalf("%q is visible: %.200q", frag, got[0])
				}
			}
		})
	}
}

// Search stays no oracle for a boundary secret: searching a prefix of it, a piece
// of it, or the part on either side of the boundary changes nothing observable.
func TestSearchOracleForASecretAcrossABoundary(t *testing.T) {
	const sec = "BoundarySecret-Zq8vK3mXp1"
	red := redact.New([]string{sec, fillerSecret})
	raw := func(s string) []obs.RawLine {
		return rawLines(t0, 0, "boot", lineWith(t, 40000, part-10, s), "done")
	}
	absent := observe(t, raw(sec), red, "zzzz-not-there")
	for _, s := range []string{"Boundary", "BoundarySecret-Zq8vK3", "BoundarySecret-Zq8vK3mXp1", "Zq8vK3mXp1", "ryS"} {
		if got := observe(t, raw(sec), red, s); got != absent {
			t.Fatalf("search %q changed an observable:\n%+v\n%+v", s, got, absent)
		}
	}
}
