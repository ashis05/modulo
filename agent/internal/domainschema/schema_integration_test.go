//go:build integration

// Package domainschema holds the migration 00004 refuse-checks for custom domains:
// uniqueness, the base-domain rule, mode and project consistency, and the
// Mode 1 cap, all enforced by the database and not by any caller.
package domainschema_test

import (
	"context"
	"fmt"
	"sync"
	"testing"

	"github.com/ashis05/modulo/agent/internal/testdb"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

type env struct {
	pool    *pgxpool.Pool
	project uuid.UUID
	app     uuid.UUID
}

func setup(t *testing.T) env {
	pool, _ := testdb.New(t)
	p := testdb.Project(t, pool, "p1")
	testdb.Installation(t, pool, 1, 1, "acme/one")
	a := testdb.App(t, pool, p, "one", 1, "main")
	return env{pool, p, a}
}

func (e env) cfAccount(t *testing.T, project uuid.UUID, accountID string) uuid.UUID {
	t.Helper()
	var id uuid.UUID
	err := e.pool.QueryRow(context.Background(),
		`INSERT INTO cf_accounts (project_id, name, account_id, sealed_api_token, key_id)
		 VALUES ($1, 'acct', $2, '\x00', 'k') RETURNING id`, project, accountID).Scan(&id)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func (e env) add(app, project uuid.UUID, host, mode string, acct *uuid.UUID) error {
	_, err := e.pool.Exec(context.Background(),
		`INSERT INTO domains (app_id, project_id, hostname, mode, cf_account_id, deadline_at)
		 VALUES ($1, $2, $3, $4, $5, now() + interval '7 days')`, app, project, host, mode, acct)
	return err
}

func TestHostnameRules(t *testing.T) {
	e := setup(t)
	acct := e.cfAccount(t, e.project, "0123456789abcdef0123456789abcdef")
	other := testdb.Project(t, e.pool, "p2")
	otherAcct := e.cfAccount(t, other, "fedcba9876543210fedcba9876543210")

	if err := e.add(e.app, e.project, "www.example.com", "saas", nil); err != nil {
		t.Fatalf("first insert: %v", err)
	}
	refuse := func(name string, err error) {
		t.Helper()
		if err == nil {
			t.Errorf("%s: want an error, got none", name)
		}
	}
	refuse("duplicate hostname", e.add(e.app, e.project, "www.example.com", "saas", nil))
	refuse("uppercase", e.add(e.app, e.project, "WWW.EXAMPLE.COM", "saas", nil))
	for _, h := range []string{"platform.test", "x.platform.test", "a.b.platform.test", "*.platform.test"} {
		refuse(h, e.add(e.app, e.project, h, "account", &acct))
	}
	for _, h := range []string{"127.0.0.1", "localhost", "a_b.example.com", "-a.example.com", "*.*.example.com"} {
		refuse(h, e.add(e.app, e.project, h, "account", &acct))
	}
	refuse("wildcard in saas", e.add(e.app, e.project, "*.example.com", "saas", nil))
	if err := e.add(e.app, e.project, "*.example.org", "account", &acct); err != nil {
		t.Errorf("wildcard in account mode: %v", err)
	}
	if err := e.add(e.app, e.project, "notplatform.test", "saas", nil); err != nil {
		t.Errorf("notplatform.test should be allowed: %v", err)
	}
	refuse("account without cf account", e.add(e.app, e.project, "a.example.net", "account", nil))
	refuse("saas with cf account", e.add(e.app, e.project, "b.example.net", "saas", &acct))
	refuse("other project's cf account", e.add(e.app, e.project, "c.example.net", "account", &otherAcct))
	refuse("app in another project", e.add(e.app, other, "d.example.net", "saas", nil))
}

func TestSaasLimitIsFifty(t *testing.T) {
	e := setup(t)
	for i := 0; i < 50; i++ {
		if err := e.add(e.app, e.project, fmt.Sprintf("h%d.example.com", i), "saas", nil); err != nil {
			t.Fatalf("insert %d: %v", i, err)
		}
	}
	if err := e.add(e.app, e.project, "h50.example.com", "saas", nil); err == nil {
		t.Fatal("the 51st saas row was accepted")
	}
	acct := e.cfAccount(t, e.project, "0123456789abcdef0123456789abcdef")
	if err := e.add(e.app, e.project, "acct.example.com", "account", &acct); err != nil {
		t.Fatalf("account mode must not count against the cap: %v", err)
	}
}

// Many concurrent inserts must still stop at 50 (the advisory lock).
func TestSaasLimitUnderConcurrency(t *testing.T) {
	e := setup(t)
	var wg sync.WaitGroup
	for i := 0; i < 80; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = e.add(e.app, e.project, fmt.Sprintf("c%d.example.com", i), "saas", nil)
		}()
	}
	wg.Wait()
	var n int
	if err := e.pool.QueryRow(context.Background(), `SELECT count(*) FROM domains WHERE mode = 'saas'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 50 {
		t.Fatalf("saas rows = %d, want exactly 50", n)
	}
}

// Migration 00010: one primary per app, only a verified non-wildcard domain,
// and the flag clears when the domain stops being active.
func TestPrimaryDomainRules(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	acct := e.cfAccount(t, e.project, "0123456789abcdef0123456789abcdef")
	mk := func(host, status string, wildcardAccount bool) uuid.UUID {
		t.Helper()
		var id uuid.UUID
		var cf *uuid.UUID
		mode := "saas"
		if wildcardAccount {
			cf, mode = &acct, "account"
		}
		err := e.pool.QueryRow(ctx,
			`INSERT INTO domains (app_id, project_id, hostname, mode, cf_account_id, status, deadline_at)
			 VALUES ($1, $2, $3, $4, $5, $6, now() + interval '7 days') RETURNING id`,
			e.app, e.project, host, mode, cf, status).Scan(&id)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	setPrimary := func(id uuid.UUID) error {
		_, err := e.pool.Exec(ctx, `UPDATE domains SET is_primary = true WHERE id = $1`, id)
		return err
	}
	a := mk("a.example.com", "active", false)
	b := mk("b.example.com", "active", false)
	pending := mk("p.example.com", "pending", false)
	wild := mk("*.example.dev", "active", true)

	if err := setPrimary(a); err != nil {
		t.Fatalf("first primary: %v", err)
	}
	if err := setPrimary(b); err == nil {
		t.Fatal("a second primary on the same app was accepted")
	}
	if err := setPrimary(pending); err == nil {
		t.Fatal("an unverified domain became primary")
	}
	if err := setPrimary(wild); err == nil {
		t.Fatal("a wildcard became primary")
	}
	// Another app may have its own primary.
	other := testdb.App(t, e.pool, e.project, "two", 1, "main")
	var o uuid.UUID
	if err := e.pool.QueryRow(ctx,
		`INSERT INTO domains (app_id, project_id, hostname, mode, status, is_primary, deadline_at)
		 VALUES ($1, $2, 'o.example.com', 'saas', 'active', true, now() + interval '7 days') RETURNING id`,
		other, e.project).Scan(&o); err != nil {
		t.Fatalf("primary on another app: %v", err)
	}
	// Leaving 'active' clears the flag instead of failing the status update.
	if _, err := e.pool.Exec(ctx, `UPDATE domains SET status = 'removing' WHERE id = $1`, a); err != nil {
		t.Fatalf("status update: %v", err)
	}
	var is bool
	if err := e.pool.QueryRow(ctx, `SELECT is_primary FROM domains WHERE id = $1`, a).Scan(&is); err != nil || is {
		t.Fatalf("flag after removing: %v %v", is, err)
	}
	// And the slot is free again.
	if err := setPrimary(b); err != nil {
		t.Fatalf("primary after the old one left: %v", err)
	}
	// The app switch defaults on.
	var on bool
	if err := e.pool.QueryRow(ctx, `SELECT redirect_to_primary FROM apps WHERE id = $1`, e.app).Scan(&on); err != nil || !on {
		t.Fatalf("redirect_to_primary default: %v %v", on, err)
	}
}

// Migration 00021: the platform domain lives in platform_settings and a trigger
// enforces the rule against it, so it fails closed and cannot be sidestepped by
// renaming a row or by moving the base domain onto an existing custom domain.
func TestBaseDomainGuard(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	if err := e.add(e.app, e.project, "www.example.com", "saas", nil); err != nil {
		t.Fatalf("insert with the base domain set: %v", err)
	}
	if _, err := e.pool.Exec(ctx, `UPDATE domains SET hostname = 'x.platform.test'`); err == nil {
		t.Error("renaming a custom domain under the platform domain must be refused")
	}
	if _, err := e.pool.Exec(ctx, `UPDATE domains SET status = 'failed'`); err != nil {
		t.Errorf("a status update must not touch the rule: %v", err)
	}
	if _, err := e.pool.Exec(ctx, `UPDATE platform_settings SET base_domain = 'example.com'`); err == nil {
		t.Error("moving the platform domain onto an existing custom domain must be refused")
	}
	if _, err := e.pool.Exec(ctx, `UPDATE platform_settings SET base_domain = 'Bad.Example'`); err == nil {
		t.Error("a malformed base domain must be refused")
	}
	if _, err := e.pool.Exec(ctx, `DELETE FROM domains`); err != nil {
		t.Fatal(err)
	}
	if _, err := e.pool.Exec(ctx, `DELETE FROM platform_settings`); err != nil {
		t.Fatal(err)
	}
	if err := e.add(e.app, e.project, "www.example.com", "saas", nil); err == nil {
		t.Error("with no base domain stored, no custom domain may be added")
	}
}
