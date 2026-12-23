//go:build integration

package dbmgr

import (
	"context"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

// On real Postgres 17 and 18 the second admin session ends with the change
// it serves, three changes in a row leave nothing, and a marker copied by an
// app session keeps nothing alive.
func TestRealHammerSessionEndsWithTheChange(t *testing.T) {
	for i, v := range []string{"17", "18"} {
		v, subnet := v, 175+i
		t.Run("postgres"+v, func(t *testing.T) {
			ctx := context.Background()
			f, cd := realFixture(t, "postgres", v, subnet)
			run := uuid.NewString()[:8]
			f.st.row.ContainerName.String = "test-race-" + run
			f.st.row.VolumeName.String = "test-race-vol-" + run
			f.row = f.st.snapshot()
			if err := f.svc.HandleCreate(ctx, f.job("database_create")); err != nil {
				t.Fatalf("create: %v", err)
			}
			f.requireStatus("ready")
			name := f.row.ContainerName.String
			admin := func(c context.Context, script string) (string, error) {
				return adminExec(c, cd, nil, f.row, script)
			}
			count := func() int {
				out, err := cd.must(ctx, "exec", name, "psql", "-X", "-tA", "-h", "/var/run/postgresql", "-U", "modulo_admin", "-d", "postgres", "-c",
					"SELECT count(*) FROM pg_stat_activity WHERE usename = 'modulo_admin' AND pid <> pg_backend_pid() AND (application_name LIKE 'modulo-adm-%' OR query LIKE '%pg_terminate_backend%')")
				if err != nil {
					t.Fatal(err)
				}
				n, err := strconv.Atoi(strings.TrimSpace(out))
				if err != nil {
					t.Fatalf("count %q: %v", out, err)
				}
				return n
			}
			waitCount := func(want int, within time.Duration) int {
				deadline := time.Now().Add(within)
				for {
					n := count()
					if n == want || time.Now().After(deadline) {
						return n
					}
					time.Sleep(200 * time.Millisecond)
				}
			}

			// Only the sessions of a change and of its hammer are counted (the
			// container's own health check also logs in as modulo_admin).
			const base = 0

			// The hammer is alive while the change runs: the change and the hammer.
			done := make(chan struct{})
			go func() {
				defer close(done)
				if _, err := WithLockHolderHammer(ctx, admin, "SELECT pg_sleep(4);\n"); err != nil {
					t.Errorf("change: %v", err)
				}
			}()
			time.Sleep(2500 * time.Millisecond)
			if n := count(); n != base+2 {
				t.Errorf("during the change %d admin sessions, want base+2 (the change and its hammer)", n)
			}
			<-done
			if n := waitCount(base, 2500*time.Millisecond); n != base {
				t.Errorf("%d admin session(s) left about 2 s after a change", n)
			}

			// Three changes in a row.
			for k := 0; k < 3; k++ {
				if _, err := WithLockHolderHammer(ctx, admin, "SELECT pg_sleep(1);\n"); err != nil {
					t.Fatal(err)
				}
			}
			if n := waitCount(base, 2500*time.Millisecond); n != base {
				t.Errorf("%d admin session(s) left after three changes in a row", n)
			}

			// A marker copied by an app session keeps a hammer alive no longer than its grace.
			app, err := pgConnect(ctx, containerIP(t, cd, f), "app", f.pw(0))
			if err != nil {
				t.Fatal(err)
			}
			defer app.Close(ctx)
			mustExec(t, app, "SET application_name = 'modulo-adm-copied'")
			hdone := make(chan struct{})
			go func() {
				defer close(hdone)
				_, _ = admin(ctx, LockHolderHammerScript("copied"))
			}()
			time.Sleep(500 * time.Millisecond)
			if n := count(); n != base+1 {
				t.Errorf("the copied-marker hammer did not start: %d sessions", n)
			}
			if n := waitCount(base, 4*time.Second); n != base {
				t.Errorf("a marker copied by an app session kept %d admin session(s) alive", n)
			}
			select {
			case <-hdone:
			case <-time.After(5 * time.Second):
				t.Error("the hammer exec did not end")
			}
		})
	}
}
