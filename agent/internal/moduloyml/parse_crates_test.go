package moduloyml

import (
	"reflect"
	"strings"
	"testing"

	"github.com/ashis05/modulo/contracts"
)

// The `crates` keys.

func TestCratesMatchContracts(t *testing.T) {
	if MaxCrates != contracts.ConfigMaxCrates {
		t.Fatal("MaxCrates differs")
	}
	if MaxCrates != contracts.MaxCratesPerProject {
		t.Fatal("MaxCrates differs from the per-project cap")
	}
	if minCrateQuotaMB != contracts.CrateQuotaMinMB || maxCrateQuotaMB != contracts.CrateQuotaMaxMB ||
		DefaultCrateQuotaMB != contracts.CrateQuotaDefaultMB || DefaultCrateEnvPrefix != contracts.CrateDefaultEnvPrefix {
		t.Fatal("parser crate numbers and contracts differ")
	}
	if crateSlugRe.String() != contracts.CrateSlugPattern || crateEnvPrefixRe.String() != contracts.CrateEnvPrefixPattern {
		t.Fatal("parser crate patterns and contracts differ")
	}
}

func TestCratesValid(t *testing.T) {
	in := `version: 2
apps:
  shop:
    port: 3000
    crates: [uploads, exports]
  worker:
    crates: [exports]
crates:
  uploads: {}
  exports:
    quota_mb: 2048
    env_prefix: EXPORTS_S3_
`
	spec, ps := parseV2(in)
	if len(ps) != 0 {
		t.Fatalf("problems: %v", ps)
	}
	want := []Crate{
		{Name: "uploads", QuotaMB: 5120, EnvPrefix: "S3_"},
		{Name: "exports", QuotaMB: 2048, EnvPrefix: "EXPORTS_S3_", WroteQuota: true, WrotePrefix: true},
	}
	if !reflect.DeepEqual(spec.Crates, want) {
		t.Fatalf("crates %+v", spec.Crates)
	}
	if !reflect.DeepEqual(spec.Apps[0].Crates, []string{"uploads", "exports"}) || !spec.Apps[0].Wrote(KeyCrates) {
		t.Fatalf("app %+v", spec.Apps[0])
	}
	if !reflect.DeepEqual(spec.Apps[0].Written, []string{"port", "crates"}) {
		t.Fatalf("written %v", spec.Apps[0].Written)
	}
}

func TestCratesEdgeCases(t *testing.T) {
	// null crate, null mapping, empty list is written, no crates key means nil.
	spec, ps := parseV2("version: 2\ncrates:\n  a:\n  b: {}\napps:\n  x:\n    crates: []\n  y: {}\n")
	if len(ps) != 0 {
		t.Fatal(ps)
	}
	if len(spec.Crates) != 2 || spec.Apps[0].Crates == nil || !spec.Apps[0].Wrote(KeyCrates) {
		t.Fatalf("%+v", spec)
	}
	if spec.Apps[1].Crates != nil || spec.Apps[1].Wrote(KeyCrates) {
		t.Fatalf("y: %+v", spec.Apps[1])
	}
	spec, ps = parseV2("version: 2\ncrates:\n")
	if len(ps) != 0 || spec.Crates != nil {
		t.Fatalf("%v %+v", ps, spec)
	}
	// Exactly 5 crates and quota bounds are fine.
	five := "version: 2\ncrates:\n  a: {quota_mb: 100}\n  b: {quota_mb: 10240}\n  c:\n  d:\n  e:\n"
	if _, ps := parseV2(five); len(ps) != 0 {
		t.Fatal(ps)
	}
}

func TestCratesRejects(t *testing.T) {
	cases := []struct{ name, in, want string }{
		{"six crates", "version: 2\ncrates:\n  a:\n  b:\n  c:\n  d:\n  e:\n  f:\n", "at most 5 crates"},
		{"quota low", "version: 2\ncrates:\n  a: {quota_mb: 99}\n", "quota_mb must be from 100 to 10240"},
		{"quota high", "version: 2\ncrates:\n  a: {quota_mb: 10241}\n", "quota_mb must be from 100 to 10240"},
		{"quota string", "version: 2\ncrates:\n  a: {quota_mb: '500'}\n", "quota_mb must be a whole number"},
		{"quota float", "version: 2\ncrates:\n  a: {quota_mb: 500.5}\n", "quota_mb must be a whole number"},
		{"quota negative", "version: 2\ncrates:\n  a: {quota_mb: -5}\n", "quota_mb must be a whole number"},
		{"prefix lower", "version: 2\ncrates:\n  a: {env_prefix: s3_}\n", "env_prefix `s3_` is not valid"},
		{"prefix no underscore", "version: 2\ncrates:\n  a: {env_prefix: UPLOADS}\n", "is not valid"},
		{"prefix too long", "version: 2\ncrates:\n  a: {env_prefix: ABCDEFGHIJKLMNOPQRSTUVWXYZ_}\n", "is not valid"},
		{"prefix number", "version: 2\ncrates:\n  a: {env_prefix: 5}\n", "env_prefix must be text"},
		{"prefix reserved modulo", "version: 2\ncrates:\n  a: {env_prefix: MODULO_S3_}\n", "is reserved"},
		{"unknown subkey", "version: 2\ncrates:\n  a: {quota: 500}\n", "unknown key `quota` in crate `a`. Only quota_mb and env_prefix"},
		{"unknown subkey public", "version: 2\ncrates:\n  a: {public: true}\n", "unknown key `public`"},
		{"scalar crate", "version: 2\ncrates:\n  a: 5\n", "must be a mapping"},
		{"list crates", "version: 2\ncrates: [a]\n", "`crates` must be a mapping"},
		{"bad name caps", "version: 2\ncrates:\n  Up: {}\n", "crate name `Up` is not valid"},
		{"bad name double dash", "version: 2\ncrates:\n  a--b: {}\n", "is not valid"},
		{"modulo prefix", "version: 2\ncrates:\n  modulo-x: {}\n", "is not valid"},
		{"digit first", "version: 2\ncrates:\n  1a: {}\n", "is not valid"},
		{"duplicate crate", "version: 2\ncrates:\n  a: {}\n  a: {}\n", "duplicate key"},
		{"bidi in name", "version: 2\ncrates:\n  \"a\\u202eb\": {}\n", "is not valid"},
		{"bidi in prefix", "version: 2\ncrates:\n  a: {env_prefix: \"A\\u202e_\"}\n", "is not valid"},
		{"control in name", "version: 2\ncrates:\n  \"a\\u0007b\": {}\n", "is not valid"},
		{"undeclared", "version: 2\napps:\n  x: {crates: [nope]}\n", "crate `nope` is not declared under `crates`"},
		{"app not a list", "version: 2\napps:\n  x: {crates: uploads}\ncrates:\n  uploads:\n", "crates must be a list"},
		{"app twice", "version: 2\napps:\n  x: {crates: [a, a]}\ncrates:\n  a:\n", "listed twice"},
		{"app too many", "version: 2\napps:\n  x: {crates: [a, b, c, d, e, f]}\ncrates:\n  a:\n  b:\n  c:\n  d:\n  e:\n", "at most 5 crates per app"},
		{"app item not a name", "version: 2\napps:\n  x: {crates: [5]}\ncrates:\n  a:\n", "each crate must be a name"},
		{"app prefix clash default", "version: 2\napps:\n  x: {crates: [a, b]}\ncrates:\n  a:\n  b:\n", "crates `a` and `b` both use the variable prefix S3_"},
		{"app prefix clash explicit", "version: 2\napps:\n  x: {crates: [a, b]}\ncrates:\n  a: {env_prefix: FILES_}\n  b: {env_prefix: FILES_}\n", "both use the variable prefix FILES_"},
		{"top-level unknown", "version: 2\ncrate: {}\n", "Only version, apps, databases and crates"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			spec, ps := parseV2(tc.in)
			if len(ps) == 0 {
				t.Fatalf("accepted: %+v", spec)
			}
			if len(spec.Apps) != 0 || len(spec.Crates) != 0 {
				t.Fatal("spec returned with problems")
			}
			var all []string
			for _, p := range ps {
				all = append(all, p.String())
			}
			if !strings.Contains(strings.Join(all, "\n"), tc.want) {
				t.Fatalf("problems %q do not contain %q", all, tc.want)
			}
		})
	}
}

// Two crates with different prefixes may share an app; the same crate list on a
// second app is independent.
func TestCratesPrefixDistinctOK(t *testing.T) {
	in := "version: 2\napps:\n  x: {crates: [a, b]}\n  y: {crates: [a]}\ncrates:\n  a:\n  b: {env_prefix: B_}\n"
	if _, ps := parseV2(in); len(ps) != 0 {
		t.Fatal(ps)
	}
}

// Version 1 is untouched: crates is not a version 1 key.
func TestV1RefusesCrates(t *testing.T) {
	if _, ps := Parse(strings.NewReader("version: 1\ncrates:\n  a:\n"), off); len(ps) == 0 {
		t.Fatal("version 1 accepted crates")
	}
}
