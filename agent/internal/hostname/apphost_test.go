package hostname

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

type appHostVectors struct {
	Zone  string `json:"zone"`
	Hosts []struct {
		Template, Slug, Host string
	} `json:"hosts"`
	Inverse []struct {
		Template, Host, Slug string
	} `json:"inverse"`
	ValidTemplates []string `json:"validTemplates"`
	BadTemplates   []string `json:"badTemplates"`
}

func loadAppHosts(t *testing.T) appHostVectors {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "..", "contracts", "testdata", "apphosts.json"))
	if err != nil {
		t.Fatal(err)
	}
	var v appHostVectors
	if err := json.Unmarshal(b, &v); err != nil {
		t.Fatal(err)
	}
	return v
}

func TestAppHostVectors(t *testing.T) {
	v := loadAppHosts(t)
	for _, c := range v.Hosts {
		if got := AppHost(c.Template, c.Slug, v.Zone); got != c.Host {
			t.Errorf("AppHost(%q,%q) = %q, want %q", c.Template, c.Slug, got, c.Host)
		}
	}
}

func TestAppHostInverseVectors(t *testing.T) {
	v := loadAppHosts(t)
	for _, c := range v.Inverse {
		tpl, err := ParseAppHostTemplate(c.Template)
		if err != nil {
			t.Fatal(err)
		}
		got, ok := tpl.Slug(c.Host, v.Zone)
		if got != c.Slug || ok != (c.Slug != "") {
			t.Errorf("Slug(%q, %q) = %q,%v, want %q", c.Template, c.Host, got, ok, c.Slug)
		}
	}
}

func TestTemplateVectors(t *testing.T) {
	v := loadAppHosts(t)
	for _, s := range v.ValidTemplates {
		if _, err := ParseAppHostTemplate(s); err != nil {
			t.Errorf("%q should be valid: %v", s, err)
		}
	}
	for _, s := range v.BadTemplates {
		if _, err := ParseAppHostTemplate(s); err == nil {
			t.Errorf("%q should be refused", s)
		}
	}
}

func TestDefaultTemplateIsValid(t *testing.T) {
	if _, err := ParseAppHostTemplate(DefaultAppHostTemplate); err != nil {
		t.Fatal(err)
	}
}
