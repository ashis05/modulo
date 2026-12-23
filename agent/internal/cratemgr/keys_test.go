package cratemgr

import (
	"strings"
	"testing"

	"github.com/ashis05/modulo/contracts"
)

func TestNewKeyHasGarageShape(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 200; i++ {
		id, secret, err := newKey()
		if err != nil {
			t.Fatal(err)
		}
		if !ValidKeyID(id) || !ValidKeySecret(secret) || len(id) != 26 || len(secret) != 64 {
			t.Fatalf("bad key %q %q", id, secret)
		}
		if seen[id] {
			t.Fatal("a key id was made twice")
		}
		seen[id] = true
	}
}

// Garage's own check is loose (8+ characters, any text); the agent's is not.
func TestKeyValidationIsStricterThanGarage(t *testing.T) {
	for _, id := range []string{"", "AKIAIOSFODNN7EXAMPLE", "GK0123", "gk0123456789abcdef01234567", "GK0123456789ABCDEF01234567", "GK0123456789abcdef0123456789", "GK0123456789abcdef0123456z"} {
		if ValidKeyID(id) {
			t.Errorf("key id %q accepted", id)
		}
	}
	if !ValidKeyID("GK0123456789abcdef01234567") {
		t.Error("a good id was refused")
	}
	for _, s := range []string{"", "abc", strings.Repeat("g", 64), strings.Repeat("A", 64), strings.Repeat("a", 63), strings.Repeat("a", 65), strings.Repeat("a", 32) + "\n" + strings.Repeat("a", 31)} {
		if ValidKeySecret(s) {
			t.Errorf("secret %q accepted", s)
		}
	}
	if !ValidKeySecret(strings.Repeat("0123456789abcdef", 4)) {
		t.Error("a good secret was refused")
	}
}

func TestSameSecret(t *testing.T) {
	if !sameSecret("abc", "abc") || sameSecret("abc", "abd") || sameSecret("abc", "ab") || sameSecret("", "a") {
		t.Fatal("sameSecret")
	}
}

func TestFitsQuota(t *testing.T) {
	const mb = 1 << 20
	cases := []struct {
		quotaMB          int32
		bytes, unf, size int64
		want             bool
	}{
		{100, 0, 0, 100 * mb, true},
		{100, 0, 0, 100*mb + 1, false},
		{100, 60 * mb, 0, 40 * mb, true},
		{100, 60 * mb, 0, 40*mb + 1, false},
		{100, 60 * mb, 30 * mb, 20 * mb, false}, // unfinished parts count
		{100, 60 * mb, 30 * mb, 10 * mb, true},
	}
	for i, c := range cases {
		if got := FitsQuota(c.quotaMB, c.bytes, c.unf, c.size); got != c.want {
			t.Errorf("case %d: %v", i, got)
		}
	}
}

func TestKeyNamesUseThePrefix(t *testing.T) {
	s := &Service{}
	if !strings.HasPrefix(s.browseKeyName("a-1234abcd"), contracts.CrateKeyNamePrefix) {
		t.Fatal("browse key name")
	}
	s.KeyPrefix = "modulo-t1-"
	if !strings.HasPrefix(s.browseKeyName("a"), "modulo-t1-") {
		t.Fatal("test prefix")
	}
}
