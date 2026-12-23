//go:build integration

package dbmgr

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/ashis05/modulo/agent/internal/dockerx"
	"github.com/ashis05/modulo/contracts"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/redis/go-redis/v9"
)

// realFixture is a fixture whose Docker is the real dockerx client on the real
// daemon. Names start with test-hj- so cleanup finds them. The "Traefik" the
// project network connects to is a throwaway container, removed afterwards.
func realFixture(t *testing.T, kind, version string, subnet int) (*fixture, *realDocker) {
	t.Helper()
	cd, err := newRealDocker()
	if err != nil {
		t.Skip("no docker client:", err)
	}
	if err := cd.Ping(context.Background()); err != nil {
		t.Skip("no docker daemon:", err)
	}
	f := newFixture(t, kind, version)
	run := uuid.NewString()[:8]
	f.st.row.ContainerName.String = "test-hj-" + run
	f.st.row.VolumeName.String = "test-hj-vol-" + run
	f.row = f.st.snapshot()
	traefik := "test-hj-traefik-" + run
	if _, err := cd.must(context.Background(), "run", "-d", "--name", traefik, "--label", "test-hj="+run, "redis:7-alpine", "sleep", "3600"); err != nil {
		t.Skip("cannot start the stand-in for Traefik:", err)
	}
	f.svc.Docker = cd
	f.svc.Traefik = traefik
	f.svc.AssignSubnet = func(context.Context, uuid.UUID) (int, error) { return subnet, nil }
	f.svc.HealthTimeout, f.svc.PollEvery = 150*time.Second, time.Second
	f.dk = nil
	t.Cleanup(func() {
		ctx := context.Background()
		_, _, _ = cd.docker(ctx, nil, nil, "rm", "-f", "-v", f.row.ContainerName.String)
		_, _, _ = cd.docker(ctx, nil, nil, "rm", "-f", "-v", traefik)
		_, _, _ = cd.docker(ctx, nil, nil, "volume", "rm", "-f", f.row.VolumeName.String)
		_, _, _ = cd.docker(ctx, nil, nil, "network", "rm", dockerx.NetworkName(f.row.ProjectID.String()))
		_ = cd.Close()
	})
	return f, cd
}

func containerIP(t *testing.T, cd *realDocker, f *fixture) string {
	t.Helper()
	out, err := cd.must(context.Background(), "inspect", "--format",
		fmt.Sprintf(`{{(index .NetworkSettings.Networks %q).IPAddress}}`, dockerx.NetworkName(f.row.ProjectID.String())), f.row.ContainerName.String)
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(out)
}

func (f *fixture) pw(i int) string { return f.passwords()[i] } // 0 app, 1 ro, 2 rw, 3 admin (redis)

func pgConnect(ctx context.Context, ip, user, pw string) (*pgx.Conn, error) {
	return pgx.Connect(ctx, fmt.Sprintf("postgres://%s:%s@%s:5432/app?sslmode=disable&connect_timeout=5", user, pw, ip))
}

func mustExec(t *testing.T, c *pgx.Conn, sql string) {
	t.Helper()
	if _, err := c.Exec(context.Background(), sql); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
}

func mustFail(t *testing.T, c *pgx.Conn, sql string) {
	t.Helper()
	if _, err := c.Exec(context.Background(), sql); err == nil {
		t.Fatalf("expected %q to be refused", sql)
	}
}

func TestRealPostgres(t *testing.T) {
	for i, v := range []string{"17", "18"} {
		v, subnet := v, 170+i
		t.Run("postgres"+v, func(t *testing.T) { realPostgres(t, v, subnet) })
	}
}

func realPostgres(t *testing.T, version string, subnet int) {
	ctx := context.Background()
	f, cd := realFixture(t, "postgres", version, subnet)
	if err := f.svc.HandleCreate(ctx, f.job(contracts.JobDatabaseCreate)); err != nil {
		t.Fatalf("create: %v", err)
	}
	f.requireStatus("ready")
	name := f.row.ContainerName.String
	img, _ := ImageFor("postgres", version)

	// The container as Docker really made it.
	out, err := cd.must(ctx, "inspect", "--format",
		`{{.Config.User}}|{{.HostConfig.ReadonlyRootfs}}|{{.HostConfig.CapDrop}}|{{.HostConfig.SecurityOpt}}|{{len .HostConfig.PortBindings}}|{{len .Mounts}}|{{range .Mounts}}{{.Type}} {{.Name}} {{.Destination}}{{end}}|{{.HostConfig.PidsLimit}}|{{.HostConfig.Memory}}`, name)
	if err != nil {
		t.Fatal(err)
	}
	want := fmt.Sprintf("70:70|true|[ALL]|[no-new-privileges:true]|0|1|volume %s %s|200|536870912", f.row.VolumeName.String, img.Mount)
	if strings.TrimSpace(out) != want {
		t.Fatalf("container:\n got %s\nwant %s", strings.TrimSpace(out), want)
	}
	ip := containerIP(t, cd, f)

	// app: owns database app, never a superuser.
	app, err := pgConnect(ctx, ip, "app", f.pw(0))
	if err != nil {
		t.Fatalf("app login: %v", err)
	}
	defer app.Close(ctx)
	mustExec(t, app, "CREATE TABLE t (id int, v text)")
	mustExec(t, app, "INSERT INTO t VALUES (1, 'precious')")
	var super bool
	if err := app.QueryRow(ctx, "SELECT rolsuper OR rolcreatedb OR rolcreaterole FROM pg_roles WHERE rolname = current_user").Scan(&super); err != nil || super {
		t.Fatalf("app is privileged: %v %v", super, err)
	}
	mustFail(t, app, "CREATE ROLE evil")
	mustFail(t, app, "COPY t TO PROGRAM 'id'")

	// modulo_ro: reads, and privilege (not the session setting) refuses writes.
	ro, err := pgConnect(ctx, ip, "modulo_ro", f.pw(1))
	if err != nil {
		t.Fatalf("ro login: %v", err)
	}
	defer ro.Close(ctx)
	var n int
	if err := ro.QueryRow(ctx, "SELECT count(*) FROM t").Scan(&n); err != nil || n != 1 {
		t.Fatalf("ro read: %d %v", n, err)
	}
	mustFail(t, ro, "INSERT INTO t VALUES (2, 'x')")
	mustExec(t, ro, "SET default_transaction_read_only = off")
	mustExec(t, ro, "SET transaction_read_only = off")
	mustFail(t, ro, "INSERT INTO t VALUES (2, 'x')") // the real barrier
	mustFail(t, ro, "UPDATE t SET v = 'x'")
	mustFail(t, ro, "CREATE TABLE evil (id int)")
	mustFail(t, ro, "SELECT pg_read_file('/etc/passwd')")
	mustFail(t, ro, "SELECT pg_ls_dir('.')")
	mustFail(t, ro, "CREATE ROLE evil")
	var members int
	_ = ro.QueryRow(ctx, `SELECT count(*) FROM pg_auth_members m JOIN pg_roles r ON r.oid = m.member WHERE r.rolname = 'modulo_ro'
		AND m.roleid::regrole::text IN ('pg_read_server_files','pg_write_server_files','pg_execute_server_program','pg_signal_backend','pg_monitor')`).Scan(&members)
	if members != 0 {
		t.Fatal("modulo_ro holds a server-file or program role")
	}

	// modulo_rw: sessions start as app, so what it creates belongs to app.
	rw, err := pgConnect(ctx, ip, "modulo_rw", f.pw(2))
	if err != nil {
		t.Fatalf("rw login: %v", err)
	}
	defer rw.Close(ctx)
	mustExec(t, rw, "CREATE TABLE t2 (id int)")
	mustExec(t, rw, "INSERT INTO t VALUES (3, 'from rw')")
	var owner string
	if err := rw.QueryRow(ctx, "SELECT tableowner FROM pg_tables WHERE tablename = 't2'").Scan(&owner); err != nil || owner != "app" {
		t.Fatalf("t2 owner %q %v", owner, err)
	}
	mustExec(t, app, "ALTER TABLE t2 ADD COLUMN extra text") // the app can still alter it
	mustFail(t, rw, "CREATE ROLE evil")
	mustFail(t, rw, "SELECT pg_read_file('/etc/passwd')")

	// modulo_admin: socket only. No password, no TCP.
	for _, pw := range []string{"", "x", f.pw(0), f.pw(1)} {
		if c, err := pgx.Connect(ctx, fmt.Sprintf("postgres://modulo_admin:%s@%s:5432/postgres?sslmode=disable&connect_timeout=5", pw, ip)); err == nil {
			c.Close(ctx)
			t.Fatalf("modulo_admin logged in over TCP with %q", pw)
		}
	}
	// And a wrong password for app is refused.
	if c, err := pgConnect(ctx, ip, "app", "wrong"); err == nil {
		c.Close(ctx)
		t.Fatal("wrong password accepted")
	}

	// The init script is idempotent against a database that holds data.
	if err := f.svc.initDatabase(ctx, f.st.snapshot(), mustPasswords(t, f)); err != nil {
		t.Fatalf("second init: %v", err)
	}
	if err := f.svc.initDatabase(ctx, f.st.snapshot(), mustPasswords(t, f)); err != nil {
		t.Fatalf("third init: %v", err)
	}
	assertRow := func(label string) {
		t.Helper()
		c, err := pgConnect(ctx, containerIP(t, cd, f), "app", f.pw(0))
		if err != nil {
			t.Fatalf("%s: app login: %v", label, err)
		}
		defer c.Close(ctx)
		var v string
		if err := c.QueryRow(ctx, "SELECT v FROM t WHERE id = 1").Scan(&v); err != nil || v != "precious" {
			t.Fatalf("%s: data lost: %q %v", label, v, err)
		}
	}
	assertRow("after re-init")

	// Restart keeps the data.
	f.st.role = "developer"
	if err := f.svc.HandleRestart(ctx, f.job(contracts.JobDatabaseRestart)); err != nil {
		t.Fatalf("restart: %v", err)
	}
	f.requireStatus("ready")
	assertRow("after restart")

	// A create retried against a healthy database changes nothing; against a lost
	// container it recreates on the same volume.
	f.st.row.Status = "error"
	if err := f.svc.HandleCreate(ctx, f.job(contracts.JobDatabaseCreate)); err != nil {
		t.Fatalf("create retry: %v", err)
	}
	assertRow("after create retry on a healthy container")
	if _, _, err := cd.docker(ctx, nil, nil, "rm", "-f", name); err != nil {
		t.Fatal(err)
	}
	f.st.row.Status = "error"
	if err := f.svc.HandleCreate(ctx, f.job(contracts.JobDatabaseCreate)); err != nil {
		t.Fatalf("create retry after the container was lost: %v", err)
	}
	assertRow("after recreating the container")
	f.requireStatus("ready")

	// Rotation: old refused, new works, an open connection survives.
	f.st.role = "admin"
	f.rd.targets = []RedeployTarget{{AppID: uuid.New(), ProjectID: f.row.ProjectID, BuildID: uuid.New(), ImageRef: "x"}}
	oldPw := f.pw(0)
	held, err := pgConnect(ctx, containerIP(t, cd, f), "app", oldPw)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close(ctx)
	if err := f.svc.HandleRotate(ctx, f.job(contracts.JobDatabaseRotate)); err != nil {
		t.Fatalf("rotate: %v", err)
	}
	newPw := f.pw(0)
	if newPw == oldPw {
		t.Fatal("password unchanged")
	}
	ip = containerIP(t, cd, f)
	if c, err := pgConnect(ctx, ip, "app", oldPw); err == nil {
		c.Close(ctx)
		t.Fatal("the old password still works")
	}
	c2, err := pgConnect(ctx, ip, "app", newPw)
	if err != nil {
		t.Fatalf("new password refused: %v", err)
	}
	c2.Close(ctx)
	var one int
	if err := held.QueryRow(ctx, "SELECT 1").Scan(&one); err != nil || one != 1 {
		t.Fatalf("the open connection did not survive: %v", err)
	}
	if len(f.rd.queued) != 1 || f.st.snapshot().Error.Valid {
		t.Fatal("redeploy or marker")
	}
	// The browser roles are untouched by the rotation.
	if c, err := pgConnect(ctx, ip, "modulo_ro", f.pw(1)); err != nil {
		t.Fatalf("ro after rotation: %v", err)
	} else {
		c.Close(ctx)
	}

	// Delete removes everything.
	f.st.role = "owner"
	f.st.mu.Lock()
	f.st.row.Status = "deleting"
	f.st.mu.Unlock()
	if err := f.svc.HandleDelete(ctx, f.job(contracts.JobDatabaseDelete)); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if st, _ := cd.InspectState(ctx, name); st.Exists {
		t.Fatal("container left")
	}
	if ok, _ := cd.VolumeExists(ctx, f.row.VolumeName.String); ok {
		t.Fatal("volume left")
	}
	if code, _, _ := cd.docker(ctx, nil, nil, "network", "inspect", dockerx.NetworkName(f.row.ProjectID.String())); code == 0 {
		t.Fatal("network left")
	}
	if !f.st.deleted {
		t.Fatal("row left")
	}
}

func mustPasswords(t *testing.T, f *fixture) dbPasswords {
	t.Helper()
	p, err := openPasswords(f.svc.Sealer, f.st.snapshot())
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func rdb(ip, user, pw string) *redis.Client {
	return redis.NewClient(&redis.Options{Addr: ip + ":6379", Username: user, Password: pw, DialTimeout: 5 * time.Second, DisableIdentity: true})
}

func TestRealRedis(t *testing.T) {
	for i, v := range []string{"7", "8"} {
		v, subnet := v, 174+i
		t.Run("redis"+v, func(t *testing.T) { realRedis(t, v, subnet) })
	}
}

func realRedis(t *testing.T, version string, subnet int) {
	ctx := context.Background()
	f, cd := realFixture(t, "redis", version, subnet)
	if err := f.svc.HandleCreate(ctx, f.job(contracts.JobDatabaseCreate)); err != nil {
		t.Fatalf("create: %v", err)
	}
	f.requireStatus("ready")
	name := f.row.ContainerName.String

	out, err := cd.must(ctx, "inspect", "--format",
		`{{.Config.User}}|{{.HostConfig.ReadonlyRootfs}}|{{.HostConfig.CapDrop}}|{{len .HostConfig.PortBindings}}|{{len .Mounts}}|{{range .Mounts}}{{.Type}} {{.Name}} {{.Destination}}{{end}}`, name)
	if err != nil {
		t.Fatal(err)
	}
	want := fmt.Sprintf("999:1000|true|[ALL]|0|1|volume %s /data", f.row.VolumeName.String)
	if strings.TrimSpace(out) != want {
		t.Fatalf("container:\n got %s\nwant %s", strings.TrimSpace(out), want)
	}
	ip := containerIP(t, cd, f)

	app := rdb(ip, "app", f.pw(0))
	defer app.Close()
	if err := app.Set(ctx, "k", "precious", 0).Err(); err != nil {
		t.Fatalf("app set: %v", err)
	}
	if err := app.Do(ctx, "CONFIG", "GET", "dir").Err(); err == nil {
		t.Fatal("app may run CONFIG (an @admin command)")
	}
	if err := app.Do(ctx, "DEBUG", "SLEEP", 0).Err(); err == nil {
		t.Fatal("app may run DEBUG")
	}
	// The default user is off.
	if err := rdb(ip, "", "").Ping(ctx).Err(); err == nil {
		t.Fatal("default user works without a password")
	}
	if err := rdb(ip, "default", f.pw(0)).Ping(ctx).Err(); err == nil {
		t.Fatal("default user works")
	}
	ro := rdb(ip, "modulo_ro", f.pw(1))
	defer ro.Close()
	if v, err := ro.Get(ctx, "k").Result(); err != nil || v != "precious" {
		t.Fatalf("ro get: %q %v", v, err)
	}
	for _, c := range [][]any{{"SET", "k", "x"}, {"DEL", "k"}, {"INFO"}, {"KEYS", "*"}, {"CONFIG", "GET", "dir"}, {"FLUSHALL"}, {"EVAL", "return 1", 0}} {
		if err := ro.Do(ctx, c...).Err(); err == nil {
			t.Fatalf("modulo_ro may run %v", c)
		}
	}
	if err := ro.Do(ctx, "SCAN", 0).Err(); err != nil {
		t.Fatalf("ro scan: %v", err)
	}
	rw := rdb(ip, "modulo_rw", f.pw(2))
	defer rw.Close()
	if err := rw.Do(ctx, "SET", "k", "x").Err(); err == nil {
		t.Fatal("modulo_rw may SET")
	}
	if err := rw.Set(ctx, "other", "1", 0).Err(); err == nil {
		t.Fatal("modulo_rw may SET")
	}
	if err := app.Set(ctx, "tmp", "1", 0).Err(); err != nil {
		t.Fatal(err)
	}
	if n, err := rw.Del(ctx, "tmp").Result(); err != nil || n != 1 {
		t.Fatalf("rw del: %d %v", n, err)
	}
	if err := rdb(ip, "modulo_health", "x").Ping(ctx).Err(); err != nil {
		t.Fatalf("health ping: %v", err)
	}
	if err := rdb(ip, "modulo_health", "x").Get(ctx, "k").Err(); err == nil || err.Error() == "redis: nil" {
		t.Fatalf("modulo_health may GET: %v", err)
	}
	if err := rdb(ip, "app", "wrong").Ping(ctx).Err(); err == nil {
		t.Fatal("wrong password accepted")
	}
	// Init is a check only and repeatable.
	for i := 0; i < 2; i++ {
		if err := f.svc.initDatabase(ctx, f.st.snapshot(), mustPasswords(t, f)); err != nil {
			t.Fatalf("init %d: %v", i, err)
		}
	}
	assertKey := func(label string) {
		t.Helper()
		c := rdb(containerIP(t, cd, f), "app", f.pw(0))
		defer c.Close()
		if v, err := c.Get(ctx, "k").Result(); err != nil || v != "precious" {
			t.Fatalf("%s: data lost: %q %v", label, v, err)
		}
	}
	time.Sleep(2 * time.Second) // appendfsync everysec
	f.st.role = "developer"
	if err := f.svc.HandleRestart(ctx, f.job(contracts.JobDatabaseRestart)); err != nil {
		t.Fatalf("restart: %v", err)
	}
	assertKey("after restart")
	// A container lost and recreated on the same volume.
	if _, _, err := cd.docker(ctx, nil, nil, "rm", "-f", name); err != nil {
		t.Fatal(err)
	}
	f.st.row.Status = "error"
	if err := f.svc.HandleCreate(ctx, f.job(contracts.JobDatabaseCreate)); err != nil {
		t.Fatalf("create retry: %v", err)
	}
	assertKey("after recreating the container")

	// Rotation: no recreate, so an open connection survives; the old password is
	// refused, the new one works, and it stays that way after a restart.
	f.st.role = "admin"
	oldPw := f.pw(0)
	held := rdb(containerIP(t, cd, f), "app", oldPw)
	defer held.Close()
	if err := held.Ping(ctx).Err(); err != nil {
		t.Fatal(err)
	}
	idBefore, _ := cd.InspectState(ctx, name)
	if err := f.svc.HandleRotate(ctx, f.job(contracts.JobDatabaseRotate)); err != nil {
		t.Fatalf("rotate: %v", err)
	}
	idAfter, _ := cd.InspectState(ctx, name)
	if idBefore.ID != idAfter.ID {
		t.Fatal("the container was recreated")
	}
	newPw := f.pw(0)
	check := func(label string) {
		t.Helper()
		ip := containerIP(t, cd, f)
		if err := rdb(ip, "app", oldPw).Ping(ctx).Err(); err == nil {
			t.Fatalf("%s: the old password still works", label)
		}
		c := rdb(ip, "app", newPw)
		defer c.Close()
		if v, err := c.Get(ctx, "k").Result(); err != nil || v != "precious" {
			t.Fatalf("%s: new password: %q %v", label, v, err)
		}
	}
	check("after rotation")
	if err := held.Ping(ctx).Err(); err != nil {
		t.Fatalf("the open connection did not survive: %v", err)
	}
	if err := f.svc.HandleRestart(ctx, f.job(contracts.JobDatabaseRestart)); err != nil {
		t.Fatalf("restart: %v", err)
	}
	check("after a restart following the rotation")
	// Even a container recreated from a stale env keeps the rotated password.
	if _, _, err := cd.docker(ctx, nil, nil, "rm", "-f", name); err != nil {
		t.Fatal(err)
	}
	f.st.row.Status = "error"
	f.st.role = "owner"
	if err := f.svc.HandleCreate(ctx, f.job(contracts.JobDatabaseCreate)); err != nil {
		t.Fatalf("create retry: %v", err)
	}
	check("after a recreate following the rotation")
	// The browser users are untouched.
	if err := rdb(containerIP(t, cd, f), "modulo_ro", f.pw(1)).Ping(ctx).Err(); err != nil {
		t.Fatalf("ro after rotation: %v", err)
	}

	f.st.mu.Lock()
	f.st.row.Status = "deleting"
	f.st.mu.Unlock()
	if err := f.svc.HandleDelete(ctx, f.job(contracts.JobDatabaseDelete)); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if st, _ := cd.InspectState(ctx, name); st.Exists {
		t.Fatal("container left")
	}
	if ok, _ := cd.VolumeExists(ctx, f.row.VolumeName.String); ok {
		t.Fatal("volume left")
	}
}
