//go:build integration

package configplan_test

import (
	"context"
	"testing"

	"github.com/ashis05/modulo/agent/internal/configplan"
	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/agent/internal/testdb"
	"github.com/google/uuid"
)

func TestLoadStateReadsOneProject(t *testing.T) {
	pool, _ := testdb.New(t)
	ctx := context.Background()
	testdb.Installation(t, pool, 5, 50, "acme/mono")
	testdb.Installation(t, pool, 6, 60, "acme/else")
	proj := testdb.Project(t, pool, "proj")
	other := testdb.Project(t, pool, "other")
	web := testdb.App(t, pool, proj, "web", 50, "main")
	testdb.App(t, pool, proj, "staging-web", 50, "staging")
	testdb.App(t, pool, other, "taken", 60, "main")
	var src uuid.UUID
	if err := pool.QueryRow(ctx, `INSERT INTO config_sources (project_id, repo_id, branch) VALUES ($1, 50, 'main') RETURNING id`, proj).Scan(&src); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE apps SET config_source_id = $2, managed_fields = ARRAY['port','memory'], port = 9000, health_path = '/h' WHERE id = $1`, web, src); err != nil {
		t.Fatal(err)
	}
	var dbID uuid.UUID
	if err := pool.QueryRow(ctx, `INSERT INTO databases (project_id, slug, kind, version, memory_mb, cpu_millis, disk_quota_mb)
		VALUES ($1, 'main', 'postgres', '18', 256, 500, 1024) RETURNING id`, proj).Scan(&dbID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO database_links (database_id, app_id, project_id, env_key, config_source_id) VALUES ($1, $2, $3, 'DATABASE_URL', $4)`, dbID, web, proj, src); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO env_vars (project_id, key, sealed_value, key_id) VALUES ($1, 'SHARED', '\x00', 'k')`, proj); err != nil {
		t.Fatal(err)
	}

	st, err := configplan.LoadState(ctx, db.New(pool), proj, 50, "main", src)
	if err != nil {
		t.Fatal(err)
	}
	if !st.Connected || len(st.Apps) != 1 {
		t.Fatalf("state %+v", st)
	}
	a := st.Apps[0]
	if a.Slug != "web" || !a.Active || !a.Owned || a.Port != 9000 || a.Health != "/h" || len(a.Managed) != 2 || a.Memory != 256 || !a.ReadOnly {
		t.Fatalf("app %+v", a)
	}
	if len(st.TakenSlugs) != 2 { // staging-web (other branch) and taken (other project)
		t.Fatalf("taken %v", st.TakenSlugs)
	}
	if len(st.Databases) != 1 || len(st.Links) != 1 || !st.Links[0].Owned || st.Links[0].Env != "DATABASE_URL" {
		t.Fatalf("databases %v links %v", st.Databases, st.Links)
	}
	if len(st.EnvKeys) != 1 || st.EnvKeys[0] != (configplan.EnvKey{Key: "SHARED"}) {
		t.Fatalf("env %v", st.EnvKeys)
	}
	if st.Totals.Project != 1 || st.Totals.Platform != 1 || st.Totals.DiskMB != 1024 || st.Totals.MemoryMB != 256 {
		t.Fatalf("totals %+v", st.Totals)
	}

	// Not connected: nothing is owned.
	st, err = configplan.LoadState(ctx, db.New(pool), proj, 50, "main", uuid.Nil)
	if err != nil {
		t.Fatal(err)
	}
	if st.Connected || st.Apps[0].Owned || st.Links[0].Owned {
		t.Fatalf("not connected but owned: %+v", st)
	}
}
