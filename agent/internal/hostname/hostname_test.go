package hostname

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ashis05/modulo/contracts"
)

type vectors struct {
	BaseDomain string `json:"baseDomain"`
	Normalize  []struct {
		Input string `json:"input"`
		Want  string `json:"want"`
		Error string `json:"error"`
	} `json:"normalize"`
	Validate []struct {
		Hostname string `json:"hostname"`
		Mode     string `json:"mode"`
		Reason   string `json:"reason"`
		Repeat   *struct {
			Label  string `json:"label"`
			Times  int    `json:"times"`
			Suffix string `json:"suffix"`
		} `json:"repeat"`
	} `json:"validate"`
	Apex []struct {
		Hostname string `json:"hostname"`
		Apex     bool   `json:"apex"`
	} `json:"apex"`
}

func load(t *testing.T) vectors {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "..", "contracts", "testdata", "hostnames.json"))
	if err != nil {
		t.Fatal(err)
	}
	var v vectors
	if err := json.Unmarshal(b, &v); err != nil {
		t.Fatal(err)
	}
	return v
}

func TestNormalizeVectors(t *testing.T) {
	for _, c := range load(t).Normalize {
		got, err := Normalize(c.Input)
		if c.Error != "" {
			if err == nil {
				t.Errorf("Normalize(%q) = %q, want an error", c.Input, got)
			}
			continue
		}
		if err != nil || got != c.Want {
			t.Errorf("Normalize(%q) = %q, %v; want %q", c.Input, got, err, c.Want)
		}
	}
}

func TestValidateVectors(t *testing.T) {
	v := load(t)
	for _, c := range v.Validate {
		h := c.Hostname
		if c.Repeat != nil {
			h = strings.Repeat(c.Repeat.Label, c.Repeat.Times) + c.Repeat.Suffix
		}
		if got := Validate(h, contracts.DomainMode(c.Mode), v.BaseDomain); string(got) != c.Reason {
			t.Errorf("Validate(%q, %s) = %q, want %q", h, c.Mode, got, c.Reason)
		}
	}
}

func TestApexVectors(t *testing.T) {
	for _, c := range load(t).Apex {
		if got := IsApex(c.Hostname); got != c.Apex {
			t.Errorf("IsApex(%q) = %v, want %v", c.Hostname, got, c.Apex)
		}
	}
}
