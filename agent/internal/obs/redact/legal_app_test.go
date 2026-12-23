package redact

import (
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"math/rand/v2"
	"strings"
	"testing"
)

// The panel lets a scope (the project level, and each app) hold 200 variables and
// panelScopeBytes of plaintext (panel/src/server/routes/env.ts MAX_SCOPE_VARS and
// MAX_SCOPE_BYTES). A legal app is both scopes, plus the running container's old
// values after an env edit, plus the linked databases' passwords and URLs. The
// agent's caps must hold all of that for realistic values.
const (
	panelScopeVars  = 200
	panelScopeBytes = 48 << 10
)

// realisticScope makes n variables that fill about `bytes` of plaintext with a
// realistic mix: tokens (hex), base64 secrets (+ / = in them, the worst for
// encoded forms), URLs with a password and a query, JSON blobs and plain words.
func realisticScope(seed uint64, n, bytes int) []string {
	rng := rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15))
	avg := bytes / n
	out := make([]string, 0, n)
	used := 0
	for i := 0; i < n; i++ {
		size := avg
		if i == n-1 {
			size = bytes - used
		}
		buf := make([]byte, size)
		for j := range buf {
			buf[j] = byte(rng.UintN(256))
		}
		var v string
		switch i % 10 {
		case 0, 1, 2, 3: // 40%: hex tokens
			v = hex.EncodeToString(buf)[:size]
		case 4, 5, 6: // 30%: base64 (std alphabet: + / =)
			v = base64.StdEncoding.EncodeToString(buf)
			v = v[:min(size, len(v))]
		case 7: // 10%: a URL with a password and a query
			pw := base64.RawURLEncoding.EncodeToString(buf[:min(24, len(buf))])
			v = fmt.Sprintf("postgres://app:%s@db-%d.internal:5432/app?sslmode=require&options=-c%%20search_path%%3Dpublic", pw, i)
			v += "&x=" + hex.EncodeToString(buf)
			v = v[:min(size, len(v))]
		case 8: // 10%: a JSON blob
			v = fmt.Sprintf(`{"client_id":"%x","private_key":"%s","note":"a \"quoted\" <value> & more"}`, buf[:4], base64.StdEncoding.EncodeToString(buf))
			v = v[:min(size, len(v))]
		default: // 10%: words
			v = strings.Repeat(fmt.Sprintf("word%d-", rng.UintN(1e6)), size/9+1)[:size]
		}
		if len(v) < size { // pad short forms so the scope is full
			v += strings.Repeat("x", size-len(v))
		}
		out = append(out, v)
		used += len(v)
	}
	return out
}

func TestALegalAppFitsTheCapsWithItsContainersOldValues(t *testing.T) {
	project := realisticScope(1, panelScopeVars, panelScopeBytes)
	app := realisticScope(2, panelScopeVars, panelScopeBytes)
	oldProject := realisticScope(3, panelScopeVars, panelScopeBytes)
	oldApp := realisticScope(4, panelScopeVars, panelScopeBytes)
	dbValues := []string{
		"Zx9-linked-database-password-AAAA", "postgres://u:Zx9-linked-database-password-AAAA@db-main:5432/app",
		"Qw8-other-database-password-BBBB", "postgres://u:Qw8-other-database-password-BBBB@db-two:5432/app",
	}
	all := append(append(append([]string{}, project...), app...), dbValues...)
	db, err := Build(all)
	if err != nil {
		t.Fatalf("the database's values for a full app: %v", err)
	}
	t.Logf("a full app: %d values, %d KB, %d needles, %d KB of needles", db.nValues, db.inBytes>>10, len(db.needles), db.needleBytes>>10)

	// Every old container value is different from the database's now.
	old := append(append([]string{}, oldProject...), oldApp...)
	full, err := db.Extend(old)
	if err != nil {
		t.Fatalf("a full app plus all-different old container values: %v (needles %d KB)", err, db.needleBytes>>10)
	}
	t.Logf("plus a whole different set of old values: %d values, %d KB, %d needles, %d KB of needles", full.nValues, full.inBytes>>10, len(full.needles), full.needleBytes>>10)
	if full.needleBytes > MaxNeedleBytes*85/100 {
		t.Errorf("only %d%% of the needle cap is left", 100-full.needleBytes*100/MaxNeedleBytes)
	}

	// An unchanged app: the container's values are the database's. Nothing is
	// counted twice, against any cap.
	same, err := db.Extend(append(append([]string{}, project...), app...))
	if err != nil {
		t.Fatal(err)
	}
	if same.nValues != db.nValues || same.inBytes != db.inBytes || same.needleBytes != db.needleBytes {
		t.Errorf("an unchanged app was charged twice: %d/%d/%d vs %d/%d/%d", same.nValues, same.inBytes, same.needleBytes, db.nValues, db.inBytes, db.needleBytes)
	}
	u, err := db.Union(same)
	if err != nil || u.nValues != db.nValues || u.needleBytes != db.needleBytes {
		t.Errorf("union of identical redactors: %v %d/%d", err, u.nValues, u.needleBytes)
	}
	// And it works.
	if got := full.Redact("a " + old[0] + " b " + project[0]); strings.Contains(got, project[0]) || strings.Contains(got, old[0]) {
		t.Errorf("%q", got)
	}
}

// A value whose every character needs escaping is the worst case: each of its
// encoded forms is as long as the value times 3. Such an app can pass the needle
// cap; it then fails closed (ErrTooLarge), which is by design.
func TestAllEscapedCharactersMayExceedTheCapAndFailClosed(t *testing.T) {
	var vals []string
	for i := 0; i < 8; i++ {
		vals = append(vals, strings.Repeat(fmt.Sprintf("<&>\"/%d ", i), 6000)[:30000])
	}
	if _, err := Build(vals); err == nil {
		t.Skip("this value set fits")
	}
	if got := New(vals).Redact("anything"); got != Marker {
		t.Fatalf("%q", got)
	}
}
