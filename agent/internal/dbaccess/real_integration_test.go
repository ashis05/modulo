//go:build integration

package dbaccess

// Real containers: Postgres 17 and 18, Redis 7 and 8 (the pinned images), the
// real dockerx client, the real admin exec path (dbmgr.AdminExec), a real
// sealed-box verifier, and a real Postgres for the rows. The gateway container
// itself is covered separately (TestGatewayContainerReal); here the focus is
// what the database does. One engine at a time, CPU-capped by the database spec.

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/agent/internal/dbmgr"
	"github.com/ashis05/modulo/agent/internal/deploy"
	"github.com/ashis05/modulo/agent/internal/deps"
	"github.com/ashis05/modulo/agent/internal/dockerx"
	"github.com/ashis05/modulo/agent/internal/secrets"
	"github.com/ashis05/modulo/contracts"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/redis/go-redis/v9"
)

// scramVerifier builds a SCRAM-SHA-256 verifier the way the browser does.
func scramVerifier(password string) string {
	salt := make([]byte, 16)
	_, _ = rand.Read(salt)
	const iter = 4096
	mac := func(key, msg []byte) []byte { h := hmac.New(sha256.New, key); h.Write(msg); return h.Sum(nil) }
	u := mac([]byte(password), append(append([]byte{}, salt...), 0, 0, 0, 1))
	salted := append([]byte{}, u...)
	for i := 1; i < iter; i++ {
		u = mac([]byte(password), u)
		for j := range salted {
			salted[j] ^= u[j]
		}
	}
	clientKey := mac(salted, []byte("Client Key"))
	stored := sha256.Sum256(clientKey)
	server := mac(salted, []byte("Server Key"))
	b := base64.StdEncoding.EncodeToString
	return fmt.Sprintf("SCRAM-SHA-256$%d:%s$%s:%s", iter, b(salt), b(stored[:]), b(server))
}

var _ = binary.BigEndian

type realWorld struct {
	*world
	kp    *secrets.Keypair
	svc   *secrets.Service
	dbmgr *dbmgr.Service
	cli   *dockerx.Client
	ip    string
	d     deps.Deps
}

func cli(t *testing.T, args ...string) string {
	t.Helper()
	out, err := exec.Command("docker", args...).CombinedOutput()
	if err != nil {
		t.Fatalf("docker %s: %v: %s", args[0], err, out)
	}
	return strings.TrimSpace(string(out))
}

type noRedeploy struct{}

func (noRedeploy) RedeployTargets(context.Context, uuid.UUID) ([]dbmgr.RedeployTarget, error) {
	return nil, nil
}
func (noRedeploy) QueueRedeploy(context.Context, dbmgr.RedeployTarget, uuid.UUID) error { return nil }

func newRealWorld(t *testing.T, kind, version string, subnet int) *realWorld {
	t.Helper()
	c, err := dockerx.New()
	if err != nil {
		t.Skip("no docker client:", err)
	}
	if err := c.Ping(context.Background()); err != nil {
		t.Skip("no docker daemon:", err)
	}
	w := newWorld(t, kind)
	ctx := context.Background()
	kp, err := secrets.LoadOrCreate(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	svc := secrets.NewService(kp, nil, nil)
	// A fresh database row in "creating" (newWorld made it ready with fake secrets).
	if _, err := w.pool.Exec(ctx, `UPDATE databases SET status='creating', sealed_password=NULL, sealed_ro_password=NULL,
		sealed_rw_password=NULL, sealed_admin_password=NULL, key_id=NULL, image_ref=NULL, version=$2 WHERE id=$1`, w.row.ID, version); err != nil {
		t.Fatal(err)
	}
	w.row, _ = w.q.GetDatabase(ctx, w.row.ID)
	traefik := "test-ta-traefik-" + w.row.ID.String()[24:]
	cli(t, "run", "-d", "--cpus", "0.2", "--name", traefik, "redis:7-alpine", "sleep", "3600")
	netName := dockerx.NetworkName(w.proj.String())
	t.Cleanup(func() {
		for _, a := range [][]string{{"rm", "-f", "-v", w.row.ContainerName.String}, {"rm", "-f", traefik},
			{"volume", "rm", "-f", w.row.VolumeName.String}, {"network", "rm", netName}} {
			_ = exec.Command("docker", a...).Run()
		}
		_ = c.Close()
	})
	ms := &dbmgr.Service{
		Store: w.q, Docker: c, Sealer: svc, Locker: &noLock{}, Redeployer: noRedeploy{},
		AssignSubnet: func(context.Context, uuid.UUID) (int, error) { return subnet, nil },
		Traefik:      traefik, HealthTimeout: 150 * time.Second, PollEvery: time.Second,
	}
	owner := w.ownerID()
	create := db.Job{ID: 1, Type: "database_create", ProjectID: uuid.NullUUID{UUID: w.proj, Valid: true}, RequestedBy: uuid.NullUUID{UUID: owner, Valid: true}}
	create.Payload, _ = json.Marshal(contracts.DatabasePayload{DatabaseID: w.row.ID.String()})
	if err := ms.HandleCreate(ctx, create); err != nil {
		t.Fatalf("create database: %v", err)
	}
	w.row, _ = w.q.GetDatabase(ctx, w.row.ID)
	if w.row.Status != "ready" {
		t.Fatalf("database status %s: %s", w.row.Status, w.row.Error.String)
	}
	d := deps.Deps{Q: w.q, Docker: c, Secrets: svc}
	w.s.Docker = c
	w.s.Sealer = svc
	w.s.Exec = func(ctx context.Context, row db.Database, script string) (string, error) {
		return dbmgr.AdminExec(ctx, d, row, script)
	}
	w.s.AssignSubnet = func(context.Context, uuid.UUID) (int, error) { return subnet, nil }
	w.s.HammerLocks = true
	ms.HammerLocks = true
	w.s.Cfg.TraefikContainer = traefik
	rw := &realWorld{world: w, kp: kp, svc: svc, dbmgr: ms, cli: c, d: d}
	rw.ip = rw.containerIP()
	// The gateway container is not what this test is about: keep it on a fake.
	w.s.Docker = &selective{Docker: c, fake: &dockerx.Fake{}}
	return rw
}

func (w *world) ownerID() uuid.UUID {
	var id uuid.UUID
	if err := w.pool.QueryRow(context.Background(), `SELECT user_id FROM memberships WHERE project_id=$1 AND role='owner'`, w.proj).Scan(&id); err != nil {
		w.t.Fatal(err)
	}
	return id
}

// selective sends gateway containers to a fake and everything else to Docker.
type selective struct {
	dockerx.Docker
	fake *dockerx.Fake
}

func isGateway(name string) bool { return strings.HasPrefix(name, "modulo-dbgate-") }

func (s *selective) CreateAndStart(ctx context.Context, spec dockerx.ContainerSpec) (string, error) {
	if isGateway(spec.Name) {
		_, _ = s.fake.EnsureNetwork(ctx, dockerx.NetworkSpec{ProjectID: strings.TrimPrefix(spec.Network, "proj_"), SubnetIndex: 9})
		return s.fake.CreateAndStart(ctx, spec)
	}
	return s.Docker.CreateAndStart(ctx, spec)
}
func (s *selective) PullImage(ctx context.Context, ref string, a dockerx.PullAuth) error {
	if strings.Contains(ref, "modulo-dbgate") {
		return nil
	}
	return s.Docker.PullImage(ctx, ref, a)
}
func (s *selective) RemoveKeepVolumes(ctx context.Context, name string) error {
	if isGateway(name) {
		return s.fake.RemoveKeepVolumes(ctx, name)
	}
	return s.Docker.RemoveKeepVolumes(ctx, name)
}
func (s *selective) ListByLabel(ctx context.Context, l map[string]string) ([]dockerx.ContainerInfo, error) {
	if _, ok := l[LabelGateway]; ok || l[contracts.LabelKind] == KindGateway {
		return s.fake.ListByLabel(ctx, l)
	}
	return s.Docker.ListByLabel(ctx, l)
}

func (w *realWorld) containerIP() string {
	return cli(w.t, "inspect", "--format", fmt.Sprintf(`{{(index .NetworkSettings.Networks %q).IPAddress}}`, dockerx.NetworkName(w.proj.String())), w.row.ContainerName.String)
}

// setLogin seals a verifier like the browser and stores it on the login.
func (w *realWorld) setVerifier(l db.DbLogin, v string) {
	w.t.Helper()
	sealed, err := secrets.Seal(w.kp.Public(), []byte(v))
	if err != nil {
		w.t.Fatal(err)
	}
	if _, err := w.pool.Exec(context.Background(), `UPDATE db_logins SET sealed_verifier=$2, key_id=$3, status='pending' WHERE id=$1`, l.ID, sealed, w.svc.KeyID()); err != nil {
		w.t.Fatal(err)
	}
}

func (w *realWorld) newLogin(email, role, access, password string) (uuid.UUID, db.DbLogin) {
	w.t.Helper()
	uid, l := w.login(email, role, access)
	v := scramVerifier(password)
	if w.row.Kind == "redis" {
		sum := sha256.Sum256([]byte(password))
		v = hex.EncodeToString(sum[:])
	}
	w.setVerifier(l, v)
	l, _ = w.q.GetDbLogin(context.Background(), l.ID)
	w.setup(uid, l)
	return uid, l
}

func (w *realWorld) pgConn(role, pw string) (*pgx.Conn, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	return pgx.Connect(ctx, fmt.Sprintf("postgres://%s:%s@%s:5432/app?sslmode=disable&connect_timeout=5", role, pw, w.ip))
}

func (w *realWorld) redisClient(user, pw string) *redis.Client {
	return redis.NewClient(&redis.Options{Addr: w.ip + ":6379", Username: user, Password: pw, DialTimeout: 5 * time.Second, MaxRetries: -1, PoolSize: 1})
}

func (w *realWorld) appPassword() string {
	s, err := w.svc.OpenSealed(w.row.SealedPassword, w.row.KeyID.String)
	if err != nil {
		w.t.Fatal(err)
	}
	return s.Value()
}

func (w *realWorld) restartDB() {
	w.t.Helper()
	j := db.Job{ID: 2, Type: "database_restart", ProjectID: uuid.NullUUID{UUID: w.proj, Valid: true}, RequestedBy: uuid.NullUUID{UUID: w.ownerID(), Valid: true}}
	j.Payload, _ = json.Marshal(contracts.DatabasePayload{DatabaseID: w.row.ID.String()})
	if err := w.dbmgr.HandleRestart(context.Background(), j); err != nil {
		w.t.Fatalf("restart: %v", err)
	}
	w.ip = w.containerIP()
}

func TestRealPostgres(t *testing.T) {
	for i, v := range []string{"17", "18"} {
		v, subnet := v, 190+i
		t.Run("postgres"+v, func(t *testing.T) { realPostgres(t, v, subnet) })
	}
}

func realPostgres(t *testing.T, version string, subnet int) {
	w := newRealWorld(t, "postgres", version, subnet)
	ctx := context.Background()

	// The app owns the data.
	app, err := w.pgConn("app", w.appPassword())
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close(ctx)
	mustPG(t, app, "CREATE TABLE t (id int, v text)", "INSERT INTO t VALUES (1, 'precious')")

	// A read login: refused until a window is open.
	rUser, rl := w.newLogin("r@example.com", "developer", "read", "readpass")
	if _, err := w.pgConn(rl.RoleName, "readpass"); err == nil {
		t.Fatal("a login worked with no window")
	}
	rwin := w.window(rl, time.Hour)
	if err := w.open(rUser, rwin); err != nil {
		t.Fatal(err)
	}
	rc, err := w.pgConn(rl.RoleName, "readpass")
	if err != nil {
		t.Fatalf("read login with an open window: %v", err)
	}
	defer rc.Close(ctx)
	var n int
	if err := rc.QueryRow(ctx, "SELECT count(*) FROM t").Scan(&n); err != nil || n != 1 {
		t.Fatalf("read: %d %v", n, err)
	}
	for _, q := range []string{"INSERT INTO t VALUES (2,'x')", "CREATE TABLE evil (a int)", "DROP TABLE t", "CREATE ROLE evil", "COPY t TO PROGRAM 'id'", "SET default_transaction_read_only = off; INSERT INTO t VALUES (3,'x')"} {
		if _, err := rc.Exec(ctx, q); err == nil {
			t.Errorf("read login ran %q", q)
		}
	}
	// Close: the live session is cut, a new login is refused.
	if err := w.close(rUser, rwin); err != nil {
		t.Fatal(err)
	}
	if err := rc.QueryRow(ctx, "SELECT 1").Scan(&n); err == nil {
		t.Fatal("a live session survived the close")
	}
	if _, err := w.pgConn(rl.RoleName, "readpass"); err == nil {
		t.Fatal("a new login worked after the close")
	}
	// Reopen with the same saved password.
	rwin2 := w.window(rl, time.Hour)
	if err := w.open(rUser, rwin2); err != nil {
		t.Fatal(err)
	}
	if c, err := w.pgConn(rl.RoleName, "readpass"); err != nil {
		t.Fatalf("reopen: %v", err)
	} else {
		c.Close(ctx)
	}
	// Regenerate the password while open: the old one stops, the new one works, the window stays.
	w.setVerifier(rl, scramVerifier("newpass1"))
	rl, _ = w.q.GetDbLogin(ctx, rl.ID)
	w.setup(rUser, rl)
	if _, err := w.pgConn(rl.RoleName, "readpass"); err == nil {
		t.Fatal("the old password still works")
	}
	if c, err := w.pgConn(rl.RoleName, "newpass1"); err != nil {
		t.Fatalf("new password: %v", err)
	} else {
		c.Close(ctx)
	}
	if err := w.close(rUser, rwin2); err != nil {
		t.Fatal(err)
	}
	// ... and while disabled.
	w.setVerifier(rl, scramVerifier("newpass2"))
	rl, _ = w.q.GetDbLogin(ctx, rl.ID)
	w.setup(rUser, rl)
	if _, err := w.pgConn(rl.RoleName, "newpass2"); err == nil {
		t.Fatal("a regenerated password worked on a disabled login")
	}

	// VALID UNTIL is a backstop: a short window stops new logins by itself.
	short := w.window(rl, 3*time.Second)
	if err := w.open(rUser, short); err != nil {
		t.Fatal(err)
	}
	if c, err := w.pgConn(rl.RoleName, "newpass2"); err != nil {
		t.Fatal(err)
	} else {
		c.Close(ctx)
	}
	time.Sleep(4 * time.Second)
	if _, err := w.pgConn(rl.RoleName, "newpass2"); err == nil {
		t.Fatal("VALID UNTIL did not stop a new login")
	}
	if err := w.s.pass(ctx, false); err != nil { // the reaper then closes the window for real
		t.Fatal(err)
	}
	if st, reason := w.winStatus(short); st != "closed" || reason != "expired" {
		t.Fatalf("short window %s %s", st, reason)
	}

	// A write login.
	wUser, wl := w.newLogin("w@example.com", "admin", "write", "writepass")
	wwin := w.window(wl, time.Hour)
	if err := w.open(wUser, wwin); err != nil {
		t.Fatal(err)
	}
	wc, err := w.pgConn(wl.RoleName, "writepass")
	if err != nil {
		t.Fatal(err)
	}
	defer wc.Close(ctx)
	mustPG(t, wc, "CREATE TABLE made_by_desktop (id int)", "INSERT INTO made_by_desktop VALUES (1)", "INSERT INTO t VALUES (9, 'w')")
	var owner string
	if err := wc.QueryRow(ctx, "SELECT tableowner FROM pg_tables WHERE tablename='made_by_desktop'").Scan(&owner); err != nil || owner != "app" {
		t.Fatalf("owner = %q %v (must be app)", owner, err)
	}
	for _, q := range []string{"COPY t TO PROGRAM 'id'", "SELECT * FROM pg_authid", "CREATE ROLE evil", "ALTER ROLE app SUPERUSER", "COPY t FROM '/etc/passwd'"} {
		if _, err := wc.Exec(ctx, q); err == nil {
			t.Errorf("write login ran %q", q)
		}
	}
	// The app still reads what the desktop user made, and the role drops cleanly.
	if _, err := app.Exec(ctx, "SELECT * FROM made_by_desktop"); err != nil {
		t.Fatalf("app cannot read the desktop user's table: %v", err)
	}
	// The database restarts while the window is open: the role persists on the volume.
	w.restartDB()
	if err := w.s.pass(ctx, false); err != nil {
		t.Fatal(err)
	}
	if c, err := w.pgConn(wl.RoleName, "writepass"); err != nil {
		t.Fatalf("after a restart: %v", err)
	} else {
		c.Close(ctx)
	}
	// ... and it is recreated from its row (the container is gone, the volume stays).
	if err := w.cli.RemoveKeepVolumes(ctx, w.row.ContainerName.String); err != nil {
		t.Fatal(err)
	}
	w.restartDB()
	if err := w.s.pass(ctx, false); err != nil {
		t.Fatal(err)
	}
	if c, err := w.pgConn(wl.RoleName, "writepass"); err != nil {
		t.Fatalf("after a recreate: %v", err)
	} else {
		c.Close(ctx)
	}
	// Demoted to developer: the write login is removed within one pass.
	if _, err := w.pool.Exec(ctx, `UPDATE memberships SET role='developer' WHERE user_id=$1`, wUser); err != nil {
		t.Fatal(err)
	}
	if err := w.s.pass(ctx, false); err != nil {
		t.Fatal(err)
	}
	if got, _ := w.q.GetDbLogin(ctx, wl.ID); got.Status != "revoked" || got.RevokedReason.String != "role_lost" {
		t.Fatalf("write login after demotion: %s %s", got.Status, got.RevokedReason.String)
	}
	if _, err := w.pgConn(wl.RoleName, "writepass"); err == nil {
		t.Fatal("a demoted user's write login still works")
	}
	app2, _ := w.pgConn("app", w.appPassword())
	defer app2.Close(ctx)
	var cnt int
	if err := app2.QueryRow(ctx, "SELECT count(*) FROM made_by_desktop").Scan(&cnt); err != nil || cnt != 1 {
		t.Fatalf("data of the removed write login: %d %v", cnt, err)
	}
	if got := w.psqlAdmin("SELECT count(*) FROM pg_roles WHERE rolname='" + wl.RoleName + "'"); got != "0" {
		t.Fatalf("role not dropped: %s", got)
	}

	// The orphan sweep drops a stray ix_ role and nothing else.
	w.psqlAdmin("CREATE ROLE ix_deadbeef0000 LOGIN")
	w.psqlAdmin("CREATE ROLE \"ix_NOTMATCHING\" LOGIN")
	if err := w.s.pass(ctx, true); err != nil {
		t.Fatal(err)
	}
	if got := w.psqlAdmin("SELECT string_agg(rolname, ',' ORDER BY rolname) FROM pg_roles WHERE rolname IN ('ix_deadbeef0000','ix_NOTMATCHING','app','modulo_ro','modulo_rw','modulo_admin')"); got != "app,ix_NOTMATCHING,modulo_admin,modulo_ro,modulo_rw" {
		t.Fatalf("after the sweep: %s", got)
	}
	// Removing a login by its owner.
	if err := w.s.HandleRemove(ctx, w.job("db_access_remove", contracts.DbLoginPayload{LoginID: rl.ID.String()}, rUser)); err != nil {
		t.Fatal(err)
	}
	if got := w.psqlAdmin("SELECT count(*) FROM pg_roles WHERE rolname='" + rl.RoleName + "'"); got != "0" {
		t.Fatalf("read role not dropped: %s", got)
	}
}

func (w *realWorld) psqlAdmin(q string) string {
	w.t.Helper()
	out, err := exec.Command("docker", "exec", "-i", w.row.ContainerName.String, "psql", "-X", "-q", "-t", "-A", "-h", "/var/run/postgresql", "-U", "modulo_admin", "-d", "postgres", "-c", q).CombinedOutput()
	if err != nil {
		w.t.Fatalf("psql: %v: %s", err, out)
	}
	return strings.TrimSpace(string(bytes.TrimSpace(out)))
}

func mustPG(t *testing.T, c *pgx.Conn, qs ...string) {
	t.Helper()
	for _, q := range qs {
		if _, err := c.Exec(context.Background(), q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
}

func TestRealRedis(t *testing.T) {
	for i, v := range []string{"7", "8"} {
		v, subnet := v, 193+i
		t.Run("redis"+v, func(t *testing.T) { realRedis(t, v, subnet) })
	}
}

func realRedis(t *testing.T, version string, subnet int) {
	w := newRealWorld(t, "redis", version, subnet)
	ctx := context.Background()
	appC := w.redisClient("app", w.appPassword())
	defer appC.Close()
	if err := appC.Set(ctx, "k", "precious", 0).Err(); err != nil {
		t.Fatal(err)
	}

	rUser, rl := w.newLogin("r@example.com", "developer", "read", "redisreadpw")
	rc := w.redisClient(rl.RoleName, "redisreadpw")
	if err := rc.Ping(ctx).Err(); err == nil {
		t.Fatal("a Redis login worked with no window")
	}
	rc.Close()
	rwin := w.window(rl, time.Hour)
	if err := w.open(rUser, rwin); err != nil {
		t.Fatal(err)
	}
	rc = w.redisClient(rl.RoleName, "redisreadpw")
	defer rc.Close()
	if v, err := rc.Get(ctx, "k").Result(); err != nil || v != "precious" {
		t.Fatalf("read: %q %v", v, err)
	}
	if err := rc.Info(ctx).Err(); err != nil {
		t.Errorf("INFO refused: %v", err)
	}
	if _, _, err := rc.Scan(ctx, 0, "*", 10).Result(); err != nil {
		t.Errorf("SCAN refused: %v", err)
	}
	for name, cmd := range map[string][]any{"SET": {"set", "x", "y"}, "DEL": {"del", "k"}, "FLUSHALL": {"flushall"}, "CONFIG": {"config", "get", "*"},
		"ACL": {"acl", "list"}, "KEYS": {"keys", "*"}, "SHUTDOWN": {"shutdown", "nosave"}, "EVAL": {"eval", "return 1", "0"}, "PUBLISH": {"publish", "c", "m"}} {
		if err := rc.Do(ctx, cmd...).Err(); err == nil {
			t.Errorf("read login ran %s", name)
		}
	}
	// Close: the live connection ends and a new login is refused.
	if err := w.close(rUser, rwin); err != nil {
		t.Fatal(err)
	}
	if err := rc.Ping(ctx).Err(); err == nil {
		t.Fatal("a live Redis connection survived the close")
	}
	fresh := w.redisClient(rl.RoleName, "redisreadpw")
	if err := fresh.Ping(ctx).Err(); err == nil {
		t.Fatal("a new login worked after the close")
	}
	fresh.Close()
	// Reopen: same password.
	rwin2 := w.window(rl, time.Hour)
	if err := w.open(rUser, rwin2); err != nil {
		t.Fatal(err)
	}
	again := w.redisClient(rl.RoleName, "redisreadpw")
	if err := again.Ping(ctx).Err(); err != nil {
		t.Fatalf("reopen: %v", err)
	}
	again.Close()

	// A write login.
	wUser, wl := w.newLogin("w@example.com", "admin", "write", "rediswritepw")
	wwin := w.window(wl, time.Hour)
	if err := w.open(wUser, wwin); err != nil {
		t.Fatal(err)
	}
	wc := w.redisClient(wl.RoleName, "rediswritepw")
	defer wc.Close()
	if err := wc.Set(ctx, "made", "by-desktop", 0).Err(); err != nil {
		t.Fatalf("write login SET: %v", err)
	}
	if err := wc.Del(ctx, "made").Err(); err != nil {
		t.Fatalf("write login DEL: %v", err)
	}
	for name, cmd := range map[string][]any{"FLUSHALL": {"flushall"}, "FLUSHDB": {"flushdb"}, "CONFIG": {"config", "get", "*"}, "ACL": {"acl", "list"},
		"SHUTDOWN": {"shutdown", "nosave"}, "DEBUG": {"debug", "sleep", "0"}, "SWAPDB": {"swapdb", "0", "1"}, "KEYS": {"keys", "*"}} {
		if err := wc.Do(ctx, cmd...).Err(); err == nil {
			t.Errorf("write login ran %s", name)
		}
	}
	if v, _ := appC.Get(ctx, "k").Result(); v != "precious" {
		t.Fatalf("data after the desktop sessions: %q", v)
	}

	// The container restarts with a window open: ACL users are runtime only and vanish.
	w.restartDB()
	appC2 := w.redisClient("app", w.appPassword())
	defer appC2.Close()
	gone := w.redisClient(wl.RoleName, "rediswritepw")
	if err := gone.Ping(ctx).Err(); err == nil {
		t.Log("note: the user survived the restart")
	}
	gone.Close()
	if err := w.s.pass(ctx, false); err != nil {
		t.Fatal(err)
	}
	back := w.redisClient(wl.RoleName, "rediswritepw")
	if err := back.Ping(ctx).Err(); err != nil {
		t.Fatalf("the reaper did not restore the open window's user: %v", err)
	}
	back.Close()
	// The closed read login comes back disabled, not enabled.
	// (rl has an open window rwin2 here, so close it first, then restart.)
	if err := w.close(rUser, rwin2); err != nil {
		t.Fatal(err)
	}
	w.restartDB()
	if err := w.s.pass(ctx, false); err != nil {
		t.Fatal(err)
	}
	off := w.redisClient(rl.RoleName, "redisreadpw")
	if err := off.Ping(ctx).Err(); err == nil {
		t.Fatal("a closed login was restored enabled")
	}
	off.Close()
	if got := w.redisAdmin("ACL LIST"); !strings.Contains(got, "user "+rl.RoleName+" off") {
		t.Fatalf("closed login user not restored as off")
	}

	// Password rotation recreates Redis with new passwords; the window's user must survive it.
	rot := db.Job{ID: 3, Type: "database_rotate_password", ProjectID: uuid.NullUUID{UUID: w.proj, Valid: true}, RequestedBy: uuid.NullUUID{UUID: w.ownerID(), Valid: true}}
	rot.Payload, _ = json.Marshal(contracts.DatabasePayload{DatabaseID: w.row.ID.String()})
	if err := w.dbmgr.HandleRotate(ctx, rot); err != nil {
		t.Fatalf("rotate: %v", err)
	}
	w.row, _ = w.q.GetDatabase(ctx, w.row.ID)
	w.ip = w.containerIP()
	if err := w.s.pass(ctx, false); err != nil { // uses the NEW admin password: the row is read fresh
		t.Fatal(err)
	}
	post := w.redisClient(wl.RoleName, "rediswritepw")
	if err := post.Ping(ctx).Err(); err != nil {
		t.Fatalf("after the rotation: %v", err)
	}
	post.Close()

	// Removing the login ends its live connections (ACL DELUSER).
	live := w.redisClient(wl.RoleName, "rediswritepw")
	if err := live.Ping(ctx).Err(); err != nil {
		t.Fatal(err)
	}
	if err := w.s.HandleRemove(ctx, w.job("db_access_remove", contracts.DbLoginPayload{LoginID: wl.ID.String()}, wUser)); err != nil {
		t.Fatal(err)
	}
	if err := live.Ping(ctx).Err(); err == nil {
		t.Fatal("ACL DELUSER left a connection open")
	}
	live.Close()

	// The sweep drops a stray ix_ user and never the permanent ones.
	w.redisAdmin("ACL SETUSER ix_deadbeef0000 off")
	w.redisAdmin("ACL SETUSER ix_NOTMATCHING off")
	if err := w.s.pass(ctx, true); err != nil {
		t.Fatal(err)
	}
	acl := w.redisAdmin("ACL LIST")
	for _, want := range []string{"user app ", "user modulo_ro ", "user modulo_rw ", "user modulo_admin ", "user default ", "user ix_NOTMATCHING "} {
		if !strings.Contains(acl, want) {
			t.Errorf("ACL lost %q", want)
		}
	}
	if strings.Contains(acl, "ix_deadbeef0000") {
		t.Error("the orphan Redis user survived")
	}
	_ = pgtype.Text{}
}

func deployEnsure(ctx context.Context, c dockerx.Docker, traefik string, proj uuid.UUID, idx int) (string, bool, error) {
	return deploy.EnsureProjectNetwork(ctx, c, traefik, proj, idx)
}

func deployRemove(ctx context.Context, c dockerx.Docker, q *db.Queries, traefik string, proj uuid.UUID) (bool, error) {
	return deploy.RemoveProjectNetworkIfUnused(ctx, c, q, traefik, proj, uuid.Nil)
}

func (w *realWorld) redisAdmin(cmd string) string {
	w.t.Helper()
	out, err := w.s.Exec(context.Background(), w.row, cmd+"\n")
	if err != nil {
		w.t.Fatalf("redis admin %q: %v", cmd, err)
	}
	return out
}

// TestGatewayContainerReal creates the gateway through the real Docker client
// and checks what Docker made: project network only, no modulo.app, read-only
// subpath mount, caps dropped, no published port, limits set.
func TestGatewayContainerReal(t *testing.T) {
	c, err := dockerx.New()
	if err != nil {
		t.Skip("no docker client:", err)
	}
	if err := c.Ping(context.Background()); err != nil {
		t.Skip("no docker daemon:", err)
	}
	defer c.Close()
	w := newWorld(t, "postgres")
	ctx := context.Background()
	run := w.row.ID.String()[24:]
	vol := "test-ta-grants-" + run
	traefik := "test-ta-gwtraefik-" + run
	netName := dockerx.NetworkName(w.proj.String())
	cli(t, "volume", "create", vol)
	cli(t, "run", "--rm", "--cpus", "0.2", "-v", vol+":/v", "redis:7-alpine", "sh", "-c", "mkdir -p /v/"+w.row.GatewayLabel+" && echo '{\"windows\":[]}' > /v/"+w.row.GatewayLabel+"/grants.json && chmod -R a+rX /v")
	cli(t, "run", "-d", "--cpus", "0.2", "--name", traefik, "redis:7-alpine", "sleep", "3600")
	t.Cleanup(func() {
		for _, a := range [][]string{{"rm", "-f", GatewayName(w.row.ID)}, {"rm", "-f", traefik}, {"volume", "rm", "-f", vol}, {"network", "rm", netName}} {
			_ = exec.Command("docker", a...).Run()
		}
	})
	w.s.Docker = c
	w.s.Volume = vol
	w.s.Cfg.TraefikContainer = traefik
	w.s.Cfg.DBGateImage = "traefik:v3.8.0"
	w.s.AssignSubnet = func(context.Context, uuid.UUID) (int, error) { return 197, nil }
	if _, _, err := deployEnsure(ctx, c, traefik, w.proj, 197); err != nil {
		t.Fatal(err)
	}
	spec, err := w.s.BuildGatewaySpec(w.row)
	if err != nil {
		t.Fatal(err)
	}
	spec.Cmd = []string{"sleep", "600"} // the real image is TG's; this checks what Docker makes of the spec
	if err := w.s.ensureContainer(ctx, w.row, spec); err != nil {
		t.Fatal(err)
	}
	got := cli(t, "inspect", "--format", `{{.Config.User}}|{{.HostConfig.ReadonlyRootfs}}|{{.HostConfig.CapDrop}}|{{.HostConfig.SecurityOpt}}|{{len .HostConfig.PortBindings}}|{{.HostConfig.PidsLimit}}|{{.HostConfig.Memory}}|{{.HostConfig.NanoCpus}}|{{len .NetworkSettings.Networks}}|{{range $k, $v := .NetworkSettings.Networks}}{{$k}}{{end}}|{{range .Mounts}}{{.Type}} {{.Name}} {{.Destination}} rw={{.RW}}{{end}}|{{with index .Config.Labels "modulo.app"}}{{.}}{{end}}|{{index .Config.Labels "modulo.kind"}}`, GatewayName(w.row.ID))
	want := fmt.Sprintf("65534:65534|true|[ALL]|[no-new-privileges:true]|0|64|33554432|100000000|1|%s|volume %s /grants rw=false||gateway", netName, vol)
	if got != want {
		t.Fatalf("container:\n got %s\nwant %s", got, want)
	}
	// The subpath is really what is mounted (only that directory is visible).
	if out := cli(t, "exec", GatewayName(w.row.ID), "sh", "-c", "ls /grants; touch /grants/x 2>&1 | head -1"); !strings.Contains(out, "grants.json") || strings.Contains(out, "dbg-") {
		t.Fatalf("grants mount: %s", out)
	}
	// A second call changes nothing; a changed setting recreates it.
	id1 := cli(t, "inspect", "--format", "{{.Id}}", GatewayName(w.row.ID))
	if err := w.s.ensureContainer(ctx, w.row, spec); err != nil {
		t.Fatal(err)
	}
	if id2 := cli(t, "inspect", "--format", "{{.Id}}", GatewayName(w.row.ID)); id1 != id2 {
		t.Fatal("an unchanged gateway was recreated")
	}
	// The project network is not removed under it, and is freed once it is gone.
	removed, err := deployRemove(ctx, c, w.q, traefik, w.proj)
	if err != nil || removed {
		t.Fatalf("network removed under a live gateway: %v %v", removed, err)
	}
	if err := w.s.removeContainers(ctx, w.row.ID); err != nil {
		t.Fatal(err)
	}
	removed, err = deployRemove(ctx, c, w.q, traefik, w.proj)
	if err != nil || !removed {
		t.Fatalf("network not freed after the gateway went: %v %v", removed, err)
	}
}
