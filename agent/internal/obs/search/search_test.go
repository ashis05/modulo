package search

import (
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/ashis05/modulo/contracts"
)

type vectors struct {
	Valid []struct {
		Input string `json:"input"`
		Ok    bool   `json:"ok"`
	} `json:"valid"`
	Match []struct {
		Line          string `json:"line"`
		Search        string `json:"search"`
		CaseSensitive bool   `json:"caseSensitive"`
		Want          bool   `json:"want"`
	} `json:"match"`
}

func load(t *testing.T) vectors {
	t.Helper()
	b, err := os.ReadFile("../../../../contracts/testdata/obs-search.json")
	if err != nil {
		t.Fatal(err)
	}
	var v vectors
	if err := json.Unmarshal(b, &v); err != nil {
		t.Fatal(err)
	}
	return v
}

func TestMatcherAgreesWithEveryMatchVector(t *testing.T) {
	v := load(t)
	if len(v.Match) < 9 {
		t.Fatalf("only %d vectors loaded", len(v.Match))
	}
	for _, c := range v.Match {
		m, err := New(c.Search, c.CaseSensitive)
		if err != nil {
			t.Errorf("%q refused: %v", c.Search, err)
			continue
		}
		if got := m.Match(c.Line); got != c.Want {
			t.Errorf("line %q search %q cs=%v: got %v want %v", c.Line, c.Search, c.CaseSensitive, got, c.Want)
		}
	}
}

func TestNewRefusesWhatValidObsSearchRefuses(t *testing.T) {
	for _, c := range load(t).Valid {
		_, err := New(c.Input, false)
		if (err == nil) != c.Ok || (err != nil && !errors.Is(err, ErrInvalid)) {
			t.Errorf("%q: err %v, want ok=%v", c.Input, err, c.Ok)
		}
		if (err == nil) != contracts.ValidObsSearch(c.Input) {
			t.Errorf("%q disagrees with ValidObsSearch", c.Input)
		}
	}
	if _, err := New(strings.Repeat("a", 200), true); err != nil {
		t.Fatal("200 refused")
	}
	if _, err := New(strings.Repeat("a", 201), true); err == nil {
		t.Fatal("201 accepted")
	}
	// The error never repeats the text.
	_, err := New("bad\ntext-s3cr3t", false)
	if err == nil || strings.Contains(err.Error(), "s3cr3t") {
		t.Fatalf("%v", err)
	}
}

func TestAllMatchesEverything(t *testing.T) {
	m := All()
	if m.Active() || !m.Match("") || !m.Match("anything") {
		t.Fatal("All")
	}
	var zero Matcher
	if !zero.Match("x") {
		t.Fatal("zero value")
	}
}

func TestNoRegexpSyntax(t *testing.T) {
	m, _ := New("a.c", true)
	if m.Match("abc") || !m.Match("a.c") {
		t.Fatal("dot is literal")
	}
	m, _ = New("(a|b)+", true)
	if m.Match("a") || !m.Match("x(a|b)+y") {
		t.Fatal("regexp syntax is literal")
	}
}
