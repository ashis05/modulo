//go:build integration

package domains

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/ashis05/modulo/agent/internal/testdb"
)

// One hostname per app and the cap are enforced by the database, whatever the agent or panel do.

func (e *env) tryInsert(app any, host string) error {
	_, err := e.pool.Exec(context.Background(),
		`INSERT INTO domains (app_id, project_id, hostname, mode, status, deadline_at)
		 SELECT $1, project_id, $2, 'saas', 'pending', now() + interval '7 days' FROM apps WHERE id = $1`, app, host)
	return err
}

func TestDatabaseOneHostnameOneAppWhateverTheCase(t *testing.T) {
	e := newEnv(t)
	other := testdb.App(t, e.pool, e.proj, "other", 10, "dev")
	if err := e.tryInsert(e.app, "www.example.com"); err != nil {
		t.Fatal(err)
	}
	for _, h := range []string{"www.example.com", "WWW.Example.com"} {
		err := e.tryInsert(other, h)
		if err == nil || !(strings.Contains(err.Error(), "domains_hostname_uk") || strings.Contains(err.Error(), "domains_hostname_lower")) {
			t.Fatalf("a second app took %q, or failed for another reason: %v", h, err)
		}
	}
}

func TestDatabaseRefusesThePlatformDomain(t *testing.T) {
	e := newEnv(t)
	for _, h := range []string{"Foo.platform.test", "foo.platform.test", "platform.test", "a.b.platform.test", "modulo.platform.test"} {
		if err := e.tryInsert(e.app, h); err == nil || !(strings.Contains(err.Error(), "domains_not_base_domain") || strings.Contains(err.Error(), "domains_hostname_lower")) {
			t.Fatalf("%q: %v", h, err)
		}
	}
	if err := e.tryInsert(e.app, "platform.test.evil.example"); err != nil {
		t.Fatalf("a name that only contains platform.test is fine: %v", err)
	}
}

func TestDatabaseCapsModeOneAtFifty(t *testing.T) {
	e := newEnv(t)
	for i := 0; i < 50; i++ {
		if err := e.tryInsert(e.app, fmt.Sprintf("h%d.example.com", i)); err != nil {
			t.Fatalf("insert %d: %v", i, err)
		}
	}
	err := e.tryInsert(e.app, "h50.example.com")
	if err == nil || !strings.Contains(err.Error(), "limit") {
		t.Fatalf("the 51st: %v", err)
	}
}
