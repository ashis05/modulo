package rawredact

import (
	"math/rand"
	"strings"
	"testing"

	"github.com/ashis05/modulo/agent/internal/dockerx"
	"github.com/ashis05/modulo/agent/internal/obs/redact"
	"github.com/ashis05/modulo/contracts"
)

func TestSecretAcrossTheSixteenKBoundaryIsHiddenBeforeTheCut(t *testing.T) {
	secret := "SeCrEt-ThatCrosses-16384-Boundary"
	line := strings.Repeat("a", 16384-12) + secret + strings.Repeat("b", 30000)
	got := Line(redact.New([]string{secret}), line, false)
	if strings.Contains(got, "SeCrEt") || strings.Contains(got, "Boundary") {
		t.Fatal("part of the secret is visible")
	}
	if len(got) > contracts.ObsLineMaxBytes || !strings.HasSuffix(got, redact.CutMarker) {
		t.Fatalf("not cut to 4 KB: %d", len(got))
	}
}

func TestSecretJustBeforeTheFourKBCutIsHiddenNotHalfShown(t *testing.T) {
	secret := "SeCrEt-VeryLongValue-0123456789"
	// The secret straddles byte 4096 of the raw line: a cut before redaction would show half.
	line := strings.Repeat("a", 4096-10) + secret + strings.Repeat("b", 100)
	got := Line(redact.New([]string{secret}), line, false)
	if strings.Contains(got, "SeCrEt") || strings.Contains(got, "VeryLong") {
		t.Fatalf("half a secret shown: %q", got[len(got)-60:])
	}
}

func TestATruncatedRawLineNeverShowsItsOwnCut(t *testing.T) {
	// A 30 KB value (the largest the redactor takes is 32 KB) printed many times
	// and once more cut by the raw cap: redaction shrinks the whole copies, so the
	// visible start of the line reaches the partial last copy, which no redaction
	// can match.
	rnd := rand.New(rand.NewSource(1))
	b := make([]byte, 30<<10)
	for i := range b {
		b[i] = 'a' + byte(rnd.Intn(26))
	}
	secret := "S3cr3t" + string(b)
	n := dockerx.LogLineRawMax / len(secret)
	raw := strings.Repeat(secret, n) + secret[:dockerx.LogLineRawMax-n*len(secret)]
	if len(raw) != dockerx.LogLineRawMax {
		t.Fatalf("test setup: %d", len(raw))
	}
	got := Line(redact.New([]string{secret}), raw, true)
	if strings.Contains(got, "S3cr3t") || strings.Contains(got, "3cr3t") {
		t.Fatal("a piece of the value is visible at the raw cut")
	}
	// Without the trim the same line leaks (the test is a real test).
	if leaked := redact.New([]string{secret}).Redact(raw); !strings.Contains(leaked, "S3cr3t") {
		t.Fatal("test setup: the partial copy should show without the trim")
	}
	// An ordinary huge line: the raw cut is far past the 4 KB cut and not shown.
	big := strings.Repeat("x", dockerx.LogLineRawMax)
	got = Line(redact.New(nil), big, true)
	if len(got) > contracts.ObsLineMaxBytes || !strings.HasPrefix(got, "xxxx") {
		t.Fatalf("%d", len(got))
	}
}

func TestANilRedactorStillHidesTokensAndCuts(t *testing.T) {
	got := Line(nil, "token ghp_abcdefghijklmnopqrstuvwxyz0123456789 end", false)
	if strings.Contains(got, "ghp_") {
		t.Fatalf("%q", got)
	}
}
