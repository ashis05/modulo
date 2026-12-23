package redact

import (
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/ashis05/modulo/contracts"
)

func TestReplacesValuesAnywhereInTheLine(t *testing.T) {
	r := New([]string{"hunter22-secret"})
	cases := map[string]string{
		"password=hunter22-secret user=bob":     "password=[redacted] user=bob",
		"hunter22-secret":                       "[redacted]",
		"a hunter22-secret b hunter22-secret c": "a [redacted] b [redacted] c",
		"xhunter22-secretx":                     "x[redacted]x",
		"nothing here":                          "nothing here",
		"hunter22-secre":                        "hunter22-secre", // a part is not the value
		`{"k":"hunter22-secret","n":1}`:         `{"k":"[redacted]","n":1}`,
		"url=postgres://u:hunter22-secret@db/x": "url=postgres://[redacted]@db/x",
	}
	for in, want := range cases {
		if got := r.Redact(in); got != want {
			t.Errorf("%q: got %q want %q", in, got, want)
		}
	}
}

func TestAdjacentValuesAndOverlapsLeaveNothing(t *testing.T) {
	r := New([]string{"abcd1234", "wxyz5678"})
	if got := r.Redact("abcd1234wxyz5678"); strings.ContainsAny(got, "1234567") || strings.Contains(got, "abcd") || strings.Contains(got, "wxyz") {
		t.Fatalf("adjacent: %q", got)
	}
	// Two values that overlap in the text: "abcdefgh" and "efghijkl" in "abcdefghijkl".
	r = New([]string{"abcdefgh", "efghijkl"})
	if got := r.Redact("x abcdefghijkl y"); got != "x [redacted] y" {
		t.Fatalf("overlap: %q", got)
	}
}

func TestValueInsideAnotherAndLongestWins(t *testing.T) {
	// "secretpassword" contains "secret": the short one is also a value.
	r := New([]string{"secret", "secretpassword"})
	if got := r.Redact("pw=secretpassword!"); got != "pw=[redacted]!" {
		t.Fatalf("%q", got)
	}
	if got := r.Redact("only secret here"); got != "only [redacted] here" {
		t.Fatalf("%q", got)
	}
}

func TestMinimumIsFourCharacters(t *testing.T) {
	if contracts.ObsMinSecretChars != 4 {
		t.Fatalf("contract minimum is %d", contracts.ObsMinSecretChars)
	}
	r := New([]string{"abc", "pw42", "1", "on", ""})
	if got := r.Redact("abc on 1 pw42 pw4"); got != "abc on 1 [redacted] pw4" {
		t.Fatalf("%q", got)
	}
	// Characters, not bytes: three multi-byte characters are still three.
	r = New([]string{"日本語", "日本語x"})
	if got := r.Redact("日本語"); got != "日本語" {
		t.Fatalf("short unicode value was hidden: %q", got)
	}
	if got := r.Redact("a 日本語x b"); got != "a [redacted] b" {
		t.Fatalf("%q", got)
	}
}

const pem = `-----BEGIN PRIVATE KEY-----
MIIEvQIBADANBgkqhkiG9w0BAQEFAASCBKcwggSjAgEAAoIBAQC7
VJTUt9Us8cKjMzEfYyjiWA4R4/M2bS1GB4t7NXp98C3SC6dVMvDu
abcdefg
-----END PRIVATE KEY-----`

func TestPEMValueEveryBodyLineHiddenArmourKept(t *testing.T) {
	r := New([]string{pem})
	lines := strings.Split(pem, "\n")
	for _, l := range lines {
		got := r.Redact("key: " + l + " end")
		switch {
		case strings.HasPrefix(l, "-----"):
			// Armour is public text (not a needle); the token patterns may still hide it.
		case len(l) >= MinLineChars:
			if got != "key: [redacted] end" {
				t.Errorf("body line %q -> %q", l, got)
			}
		default:
			// "abcdefg" is 7 characters: below the per-line minimum, a known gap.
			if got != "key: "+l+" end" {
				t.Errorf("short line %q -> %q", l, got)
			}
		}
	}
	// A private-key BEGIN line is hidden by the token patterns (logsink treats an
	// unterminated block as secret); other armour is public text and is kept.
	cert := New([]string{"-----BEGIN CERTIFICATE-----\nMIIDdzCCAl+gAwIBAgIEAgAAuTANBgkqhkiG9w0BAQUFADBaMQswCQYDVQQGEwJJ\n-----END CERTIFICATE-----"})
	for _, l := range []string{"-----BEGIN CERTIFICATE-----", "-----END CERTIFICATE-----"} {
		if got := cert.Redact(l); got != l {
			t.Errorf("armour line not kept: %q", got)
		}
	}
	if got := cert.Redact("MIIDdzCCAl+gAwIBAgIEAgAAuTANBgkqhkiG9w0BAQUFADBaMQswCQYDVQQGEwJJ"); got != "[redacted]" {
		t.Errorf("body line visible: %q", got)
	}
}

func TestMultiLineValueLoneBraceNotMangled(t *testing.T) {
	cred := "{\n  \"type\": \"service_account\",\n  \"private_key_id\": \"0123456789abcdef\"\n}"
	r := New([]string{cred})
	if got := r.Redact("if x { y() } else { z() }"); got != "if x { y() } else { z() }" {
		t.Fatalf("braces mangled: %q", got)
	}
	got := r.Redact(`  "private_key_id": "0123456789abcdef"`)
	if strings.Contains(got, "0123456789abcdef") {
		t.Fatalf("credential line visible: %q", got)
	}
	// CRLF values behave the same.
	r = New([]string{"first-line-secret\r\nsecond-line-secret\r\n"})
	if got := r.Redact("x second-line-secret y"); got != "x [redacted] y" {
		t.Fatalf("crlf: %q", got)
	}
	if got := r.Redact("a\rb"); got != "a\rb" {
		t.Fatalf("%q", got)
	}
}

func TestDatabaseURLAndPassword(t *testing.T) {
	url := "postgres://app:pa55w0rd-9f8e7d@modulo-db-0a1b2c3d:5432/app"
	r := New([]string{url, "pa55w0rd-9f8e7d"})
	got := r.Redact("connecting to " + url + " with pa55w0rd-9f8e7d")
	if strings.Contains(got, "pa55w0rd") || strings.Contains(got, "modulo-db-0a1b2c3d") {
		t.Fatalf("%q", got)
	}
	// The password alone, in a different shape of line.
	if got := r.Redact("FATAL: password authentication failed (pa55w0rd-9f8e7d)"); strings.Contains(got, "pa55w0rd") {
		t.Fatalf("%q", got)
	}
}

func TestTokensAreHiddenEvenWithNoValues(t *testing.T) {
	var nilR *Redactor
	for _, r := range []*Redactor{nilR, New(nil)} {
		got := r.Redact("auth: token ghp_abcdefghijklmnopqrstuvwxyz0123456789 ok")
		if strings.Contains(got, "ghp_abcdef") {
			t.Fatalf("%q", got)
		}
	}
}

func TestCutHappensAfterRedactionAndKeepsNoHalfSecret(t *testing.T) {
	secret := "S3cr3t-value-0123456789"
	r := New([]string{secret})
	// The secret straddles the 4 KB boundary: cutting first would leave half of it.
	pad := strings.Repeat("x", contracts.ObsLineMaxBytes-len(CutMarker)-10)
	line := pad + secret + strings.Repeat("y", 100)
	got := r.Redact(line)
	if strings.Contains(got, "S3cr3t") || strings.Contains(got, "0123456789") {
		t.Fatalf("part of the secret survived the cut")
	}
	if len(got) > contracts.ObsLineMaxBytes || !strings.HasSuffix(got, CutMarker) {
		t.Fatalf("len %d, suffix %q", len(got), got[len(got)-12:])
	}
	// A short line is untouched; the limit itself is allowed.
	exact := strings.Repeat("a", contracts.ObsLineMaxBytes)
	if r.Redact(exact) != exact {
		t.Fatal("line at the limit was cut")
	}
	if !strings.HasSuffix(r.Redact(exact+"a"), CutMarker) {
		t.Fatal("line over the limit was not cut")
	}
}

func TestCutIsUTF8Safe(t *testing.T) {
	for off := 0; off < 4; off++ {
		line := strings.Repeat("a", off) + strings.Repeat("日", 3000)
		got := Cut(line)
		if !utf8.ValidString(got) || len(got) > contracts.ObsLineMaxBytes {
			t.Fatalf("off %d: valid=%v len=%d", off, utf8.ValidString(got), len(got))
		}
	}
	if got := Cut("bad\xffbyte"); !utf8.ValidString(got) {
		t.Fatal("invalid UTF-8 survived")
	}
}

func TestValuesNeverEndUpInTheInputOrAnError(t *testing.T) {
	// New and Redact have no error path; the only output is the redacted line.
	vals := []string{"top-secret-1", "top-secret-2"}
	r := New(vals)
	if got := r.Redact("a top-secret-1 b top-secret-2"); strings.Contains(got, "top-secret") {
		t.Fatalf("%q", got)
	}
}

func TestOuterNewlinesAndWhitespaceDoNotMakeAValueMultiLine(t *testing.T) {
	for _, v := range []string{"hunter2\n", "\nhunter2", "\r\nhunter2\r\n", "  hunter2  \n", "\n\n  hunter2\n\n"} {
		r := New([]string{v})
		if got := r.Redact("pw=hunter2 end"); got != "pw=[redacted] end" {
			t.Errorf("%q: %q", v, got)
		}
	}
	// A short single line is still ignored.
	if got := New([]string{"abc\n"}).Redact("abc"); got != "abc" {
		t.Errorf("%q", got)
	}
	// A value that is only whitespace is not a secret.
	if got := New([]string{"    \n"}).Redact("a    b"); got != "a    b" {
		t.Errorf("%q", got)
	}
	// Single line with inner spaces, padded: both the padded and the trimmed form hide.
	r := New([]string{" my pass word \n"})
	if got := r.Redact("x my pass word y"); strings.Contains(got, "pass") {
		t.Errorf("%q", got)
	}
}

func TestValuesDoNotBreakTokenPatterns(t *testing.T) {
	cases := []struct {
		vals []string
		in   string
	}{
		{[]string{"postgres"}, "postgres://postgres:otherpass@host/db"},
		{[]string{"https"}, "see https://user:otherpass@host/x"},
		{[]string{"Bearer"}, "Authorization: Bearer abcdefghijklmnopqrstuvwx"},
		{[]string{"ghp_"}, "t=ghp_abcdefghijklmnopqrstuvwxyz0123456789"},
	}
	for _, c := range cases {
		got := New(c.vals).Redact(c.in)
		for _, leak := range []string{"otherpass", "abcdefghijklmnop"} {
			if strings.Contains(got, leak) {
				t.Errorf("%q -> %q leaks %q", c.in, got, leak)
			}
		}
	}
	// Tokens-first has the opposite problem: a value inside a token still hides.
	r := New([]string{"abcdefghijklmnopqrstuvwxyz0123456789"})
	if got := r.Redact("ghp_abcdefghijklmnopqrstuvwxyz0123456789 ok"); strings.Contains(got, "abcdefgh") {
		t.Fatalf("%q", got)
	}
}

func TestOutputIsDeterministicAndHandlesExistingMarkers(t *testing.T) {
	r := New([]string{"redacted", "other-secret-1"})
	line := "a [redacted] b other-secret-1 c [redacted]"
	first := r.Redact(line)
	for i := 0; i < 20; i++ {
		if r.Redact(line) != first {
			t.Fatal("not deterministic")
		}
	}
	if strings.Contains(first, "other-secret") {
		t.Fatalf("%q", first)
	}
	if again := r.Redact(first); strings.Contains(again, "other-secret") {
		t.Fatalf("%q", again)
	}
	// Plain "[redacted]" text with no matching value is left as is.
	if got := New([]string{"zzzz-secret"}).Redact("x [redacted] y"); got != "x [redacted] y" {
		t.Fatalf("%q", got)
	}
}

func TestEncodedForms(t *testing.T) {
	v := `p@ss "w0rd" <b>&/ x`
	r := New([]string{v})
	for _, in := range []string{
		`{"pw":"p@ss "w0rd" <b>&/ x"}`,
		`{"pw":"p@ss \"w0rd\" <b>&/ x"}`,
		"pw=" + url.QueryEscape(v),
		"/p/" + url.PathEscape(v),
		"raw " + v,
	} {
		got := r.Redact(in)
		for _, leak := range []string{"w0rd", "p@ss", "p%40ss"} {
			if strings.Contains(got, leak) {
				t.Errorf("%q -> %q leaks %q", in, got, leak)
			}
		}
	}
}

func TestWholeMultiLineValueInJSONLine(t *testing.T) {
	r := New([]string{pem})
	b, _ := json.Marshal(map[string]string{"key": pem})
	got := r.Redact(string(b))
	for _, leak := range []string{"MIIEvQIBADAN", "VJTUt9Us8c", "abcdefg"} {
		if strings.Contains(got, leak) {
			t.Fatalf("leaks %q: %q", leak, got)
		}
	}
}

func TestPathologicalLineIsFast(t *testing.T) {
	line := strings.Repeat("a", 256<<10)
	vals := []string{"aaaa", "aaaaaaaaaaaaaaaaaaaab", strings.Repeat("a", 5000) + "b"}
	for i := 0; i < 50; i++ {
		vals = append(vals, strings.Repeat("a", 10+i)+"%")
	}
	r := New(vals)
	start := time.Now()
	got := r.Redact(line)
	if d := time.Since(start); d > 3*time.Second*raceSlowdown {
		t.Fatalf("took %s", d)
	}
	if strings.Contains(got, "aaaa") || len(got) > contracts.ObsLineMaxBytes {
		t.Fatalf("len %d", len(got))
	}
	var many []string
	for i := 0; i < 500; i++ {
		many = append(many, fmt.Sprintf("secret-%04d-%s", i, strings.Repeat("x", 200)))
	}
	r = New(many)
	start = time.Now()
	r.Redact(strings.Repeat("hello world ", 20000))
	if d := time.Since(start); d > 3*time.Second*raceSlowdown {
		t.Fatalf("many values took %s", d)
	}
}

func TestTrimPartialSuffix(t *testing.T) {
	r := New([]string{"abcdef12"})
	for in, want := range map[string]string{
		"xxabc":          "xx",
		"xxabcdef12":     "xxabcdef12", // the whole value: Redact hides it
		"xxabcdef12abc":  "xxabcdef12",
		"xxzz":           "xxzz",
		"":               "",
		"abcdef1":        "",
		"a":              "",
		"xxabcdef12abcd": "xxabcdef12",
	} {
		if got := r.TrimPartialSuffix(in); got != want {
			t.Errorf("TrimPartialSuffix(%q) = %q, want %q", in, got, want)
		}
	}
	var none *Redactor
	if none.TrimPartialSuffix("abc") != "abc" {
		t.Error("a nil redactor trims nothing")
	}
}

func TestUnionHidesBothSets(t *testing.T) {
	a := New([]string{"old-secret-value"})
	b := New([]string{"new-secret-value"})
	u, _ := a.Union(b)
	if got := u.Redact("x old-secret-value y new-secret-value z"); strings.Contains(got, "secret-value") {
		t.Fatalf("a value survived the union: %q", got)
	}
	if got := mustUnion(a, nil).Redact("old-secret-value"); strings.Contains(got, "secret") {
		t.Fatalf("%q", got)
	}
	var none *Redactor
	if got := mustUnion(none, b).Redact("new-secret-value"); strings.Contains(got, "secret") {
		t.Fatalf("%q", got)
	}
	// The first redactor is unchanged by the union.
	if !strings.Contains(a.Redact("new-secret-value"), "new-secret-value") {
		t.Fatal("the union changed the first redactor")
	}
}

func mustUnion(a, b *Redactor) *Redactor {
	u, err := a.Union(b)
	if err != nil {
		panic(err)
	}
	return u
}
