package redact

import (
	"errors"
	"fmt"
	"net/url"
	"runtime"
	"strings"
	"testing"
	"time"
)

// maxEnv builds the largest env the caps allow made of the nastiest values:
// multi-line values of 8-character lines (one needle per line).
func maxEnv(n int) []string { return maxEnvFrom(n, 0) }

func maxEnvFrom(n, off int) []string {
	var vals []string
	ctr := off
	for v := 0; v < n; v++ {
		var b strings.Builder
		for b.Len() < MaxValueBytes-9 {
			fmt.Fprintf(&b, "%08x\n", ctr)
			ctr++
		}
		vals = append(vals, b.String())
	}
	return vals
}

func TestBuildCapsValuesBytesAndNeedles(t *testing.T) {
	// Values: 257 small ones.
	var many []string
	for i := 0; i <= MaxValues; i++ {
		many = append(many, fmt.Sprintf("value-%04d", i))
	}
	if _, err := Build(many); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("too many values: %v", err)
	}
	if _, err := Build(many[:MaxValues]); err != nil {
		t.Fatalf("exactly the cap must work: %v", err)
	}
	// One value over the single-value cap.
	if _, err := Build([]string{strings.Repeat("a", MaxValueBytes+1)}); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("one huge value: %v", err)
	}
	// 100 values of 32 KB made of 8-char lines (the reported attack): an error,
	// reached long before the memory is.
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	start := time.Now()
	if _, err := Build(maxEnv(200)); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("200 x 32 KB: %v", err)
	}
	runtime.ReadMemStats(&after)
	if d := time.Since(start); d > 2*time.Second*raceSlowdown {
		t.Errorf("rejecting took %s", d)
	}
	if grown := after.TotalAlloc - before.TotalAlloc; grown > 128<<20*raceSlowdown {
		t.Errorf("rejecting allocated %d MB", grown>>20)
	}
}

func TestAtTheCapMemoryAndTimePerLineAreBounded(t *testing.T) {
	vals := maxEnv(14) // about 900 KB of needles, near the 1 MiB cap
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	r, err := Build(vals)
	if err != nil {
		t.Fatal(err)
	}
	runtime.GC()
	runtime.ReadMemStats(&after)
	if held := int64(after.HeapAlloc) - int64(before.HeapAlloc); held > 40<<20 {
		t.Errorf("a redactor at the cap holds %d MB", held>>20)
	}
	t.Logf("redactor at the cap holds %d KB, %d needles", (int64(after.HeapAlloc)-int64(before.HeapAlloc))>>10, len(r.needles))
	// Every line of every value is hidden.
	if got := r.Redact("x 00000000 y"); got != "x [redacted] y" {
		t.Fatalf("%q", got)
	}
	line := strings.Repeat("hello world 0000abcd ", 200) // 4 KB
	// Best of several rounds: one slow sample (a busy machine, a GC pause) must not
	// fail the test, while a real blow-up makes every round slow.
	const rounds, n = 5, 100
	per := time.Duration(1<<62 - 1)
	for r0 := 0; r0 < rounds; r0++ {
		start := time.Now()
		for i := 0; i < n; i++ {
			r.Redact(line)
		}
		if p := time.Since(start) / n; p < per {
			per = p
		}
	}
	t.Logf("a 4 KB line takes %s at the cap (best of %d rounds)", per, rounds)
	if per > 5*time.Millisecond*raceSlowdown*raceLoadSlack {
		t.Errorf("a 4 KB line took %s", per)
	}
	big := strings.Repeat("0000abcd", 32<<10) // 256 KB
	bestBig := time.Duration(1<<62 - 1)
	for r0 := 0; r0 < 3; r0++ {
		start := time.Now()
		r.Redact(big)
		if d := time.Since(start); d < bestBig {
			bestBig = d
		}
	}
	if bestBig > 500*time.Millisecond*raceSlowdown {
		t.Errorf("a 256 KB line took %s (best of 3)", bestBig)
	}
}

func TestUnionAndExtendObeyTheCaps(t *testing.T) {
	a, err := Build(maxEnv(14))
	if err != nil {
		t.Fatal(err)
	}
	seed := maxEnvFrom(4, 1<<24)
	b, err := Build(seed)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.Union(b); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("union over the needle cap: %v", err)
	}
	if _, err := a.Extend(seed); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("extend over the cap: %v", err)
	}
	// A failed redactor never unions into a working one.
	f := New(maxEnv(200))
	if got := f.Redact("anything"); got != Marker {
		t.Fatalf("a redactor that failed to build must hide every line, got %q", got)
	}
	if _, err := a.Union(f); err == nil {
		t.Fatal("union with a failed redactor")
	}
	// Extend keeps the old values and adds new ones.
	e, err := New([]string{"old-secret-value"}).Extend([]string{"new-secret-value"})
	if err != nil {
		t.Fatal(err)
	}
	if got := e.Redact("old-secret-value new-secret-value"); strings.Contains(got, "secret") {
		t.Fatalf("%q", got)
	}
}

func TestAutomatonMatchesTheNaiveSearch(t *testing.T) {
	needles := []string{"abcd", "bcde", "abcdef", "cdef", "zzzz", "zzzzzz", "ab12ab12", "12ab"}
	r := New(needles)
	texts := []string{"abcdefabcd", "zzzzzzzz", "ab12ab12ab12", "xx abcdef12ab yy", "", "abc", "bcdeabcdezzzz"}
	for _, in := range texts {
		want := naive(in, needles)
		if got := r.Redact(in); got != want {
			t.Errorf("%q: got %q want %q", in, got, want)
		}
	}
}

// naive hides every occurrence of every needle and merges overlaps and touching spans.
func naive(s string, needles []string) string {
	hide := make([]bool, len(s))
	for _, n := range needles {
		for i := 0; i+len(n) <= len(s); i++ {
			if s[i:i+len(n)] == n {
				for j := i; j < i+len(n); j++ {
					hide[j] = true
				}
			}
		}
	}
	var b strings.Builder
	in := false
	for i := 0; i < len(s); i++ {
		if hide[i] {
			if !in {
				b.WriteString(Marker)
				in = true
			}
			continue
		}
		in = false
		b.WriteByte(s[i])
	}
	return b.String()
}

// Encoded forms of a value are hidden too.
func TestUrlPasswordIsHiddenWhenLoggedAlone(t *testing.T) {
	r := New([]string{"postgres://app:s3cr3t-Pa55w0rd@db:5432/app"})
	if got := r.Redact("connecting with s3cr3t-Pa55w0rd now"); strings.Contains(got, "Pa55") {
		t.Fatalf("raw password alone: %q", got)
	}
	enc := "postgres://app:p%40ss%2Fw0rd-xyz@db/app"
	r = New([]string{enc})
	if got := r.Redact("pw=p@ss/w0rd-xyz"); strings.Contains(got, "w0rd") {
		t.Fatalf("decoded password alone: %q", got)
	}
	if got := r.Redact("pw=p%40ss%2Fw0rd-xyz"); strings.Contains(got, "w0rd") {
		t.Fatalf("raw (encoded) password alone: %q", got)
	}
	// Short passwords stay (below the minimum).
	r = New([]string{"postgres://app:ab@db/app"})
	if got := r.Redact("ab"); got != "ab" {
		t.Fatalf("a 2-char password is not a needle: %q", got)
	}
}

func TestEmptyUsernameURLPassword(t *testing.T) {
	r := New(nil)
	if got := r.Redact("dial redis://:hunter22pw@cache:6379/0 failed"); strings.Contains(got, "hunter22pw") {
		t.Fatalf("empty user not hidden by pattern: %q", got)
	}
	// And a plain URL with a user is still hidden, and one without a password is left alone.
	if got := r.Redact("redis://cache:6379/0"); got != "redis://cache:6379/0" {
		t.Fatalf("%q", got)
	}
	v := New([]string{"redis://:pw-9f8e7d6c@cache:6379/0"})
	if got := v.Redact("password is pw-9f8e7d6c"); strings.Contains(got, "9f8e7d6c") {
		t.Fatalf("empty-user value password alone: %q", got)
	}
}

func TestEncodeURIComponentForm(t *testing.T) {
	secret := "pa!ss'w(o)r*d+/=ok"
	r := New([]string{secret})
	for name, form := range map[string]string{
		"encodeURIComponent": "pa!ss'w(o)r*d%2B%2F%3Dok",
		"queryEscape":        url.QueryEscape(secret),
		"pathEscape":         url.PathEscape(secret),
	} {
		if got := r.Redact("x=" + form + " y"); got != "x=[redacted] y" {
			t.Errorf("%s: %q", name, got)
		}
	}
}

func TestPHPStyleJSONEscapedSlash(t *testing.T) {
	secret := "abc/def/ghi-secret"
	r := New([]string{secret})
	if got := r.Redact(`{"token":"abc\/def\/ghi-secret"}`); strings.Contains(got, "ghi") {
		t.Fatalf("%q", got)
	}
	multi := New([]string{"first-line/ok-secret\nsecond-line/ok-secret"})
	if got := multi.Redact(`"first-line\/ok-secret"`); strings.Contains(got, "first") {
		t.Fatalf("multi-line %q", got)
	}
}

func TestLowercasePercentEncoding(t *testing.T) {
	secret := "p/w:d=1+secret"
	r := New([]string{secret})
	for _, form := range []string{"p%2Fw%3Ad%3D1%2Bsecret", "p%2fw%3ad%3d1%2bsecret"} {
		if got := r.Redact("q=" + form + "&x=1"); got != "q=[redacted]&x=1" {
			t.Errorf("%q: %q", form, got)
		}
	}
}

func TestExtendCountsExtraValuesInTheCap(t *testing.T) {
	base := New(maxEnv(14))
	if _, err := base.Extend(maxEnvFrom(6, 1<<24)); err == nil {
		t.Fatal("extra values beyond the cap must fail")
	}
}
