//go:build integration

package dbaccess

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ashis05/modulo/agent/internal/config"
	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/agent/internal/deploy"
	"github.com/ashis05/modulo/agent/internal/dockerx"
	"github.com/ashis05/modulo/agent/internal/routes"
	"github.com/ashis05/modulo/agent/internal/secrets"
	"github.com/ashis05/modulo/agent/internal/testdb"
	"github.com/ashis05/modulo/contracts"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
)

// ---- a fake database engine that understands the scripts this package sends

type fakeRole struct {
	login    bool
	until    string
	sessions int
}

type fakeEngine struct {
	mu    sync.Mutex
	roles map[string]*fakeRole
	// scripts is every script sent, to assert what was (not) run.
	scripts []string
	// failNext makes the next exec fail once.
	failNext bool
}

var (
	reCreate   = regexp.MustCompile(`CREATE ROLE (ix_[0-9a-f]{12}) NOLOGIN`)
	reEnable   = regexp.MustCompile(`ALTER ROLE (ix_[0-9a-f]{12}) LOGIN VALID UNTIL '([^']+)'`)
	reDisable  = regexp.MustCompile(`ALTER ROLE (ix_[0-9a-f]{12}) NOLOGIN`)
	reTerm     = regexp.MustCompile(`(?:pg_catalog\.)?pg_terminate_backend\(pid\)\) FROM (?:pg_catalog\.)?pg_stat_activity WHERE usename = '(ix_[0-9a-f]{12})'`)
	reDrop     = regexp.MustCompile(`DROP ROLE (ix_[0-9a-f]{12})`)
	reSessions = regexp.MustCompile(`SELECT (?:pg_catalog\.)?count\(\*\) FROM (?:pg_catalog\.)?pg_stat_activity WHERE usename = '(ix_[0-9a-f]{12})'`)
)

func newEngine() *fakeEngine { return &fakeEngine{roles: map[string]*fakeRole{}} }

func (e *fakeEngine) exec(_ context.Context, row db.Database, script string) (string, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.scripts = append(e.scripts, script)
	if e.failNext {
		e.failNext = false
		return "", fmt.Errorf("fake exec failure")
	}
	if row.Kind == "redis" {
		return e.execRedis(script)
	}
	if strings.Contains(script, "FROM pg_catalog.pg_roles r WHERE r.rolname ~") {
		var names []string
		for n := range e.roles {
			names = append(names, n)
		}
		sort.Strings(names)
		var b strings.Builder
		for _, n := range names {
			r := e.roles[n]
			l := "f"
			if r.login {
				l = "t"
			}
			fmt.Fprintf(&b, "%s|%s|%s|%d\n", n, l, r.until, r.sessions)
		}
		return b.String(), nil
	}
	if m := reSessions.FindStringSubmatch(script); m != nil && strings.Contains(script, `\t on`) {
		if r := e.roles[m[1]]; r != nil {
			return fmt.Sprintf("%d\n", r.sessions), nil
		}
		return "0\n", nil
	}
	if m := reCreate.FindStringSubmatch(script); m != nil && e.roles[m[1]] == nil {
		e.roles[m[1]] = &fakeRole{}
	}
	for _, m := range reEnable.FindAllStringSubmatch(script, -1) {
		if r := e.roles[m[1]]; r != nil {
			r.login, r.until = true, m[2]
		}
	}
	for _, m := range reDisable.FindAllStringSubmatch(script, -1) {
		if r := e.roles[m[1]]; r != nil {
			r.login = false
		}
	}
	for _, m := range reTerm.FindAllStringSubmatch(script, -1) {
		if r := e.roles[m[1]]; r != nil {
			r.sessions = 0
		}
	}
	for _, m := range reDrop.FindAllStringSubmatch(script, -1) {
		delete(e.roles, m[1])
	}
	return "", nil
}

// A Redis fake: ACL users live in the same map (login = "on").
var (
	reACLSet = regexp.MustCompile(`ACL SETUSER (ix_[0-9a-f]{12}) reset (on|off) `)
	reACLDel = regexp.MustCompile(`ACL DELUSER (ix_[0-9a-f]{12})`)
	reKill   = regexp.MustCompile(`CLIENT KILL USER (ix_[0-9a-f]{12})`)
)

func (e *fakeEngine) execRedis(script string) (string, error) {
	switch {
	case strings.HasPrefix(script, "ACL LIST"):
		var b strings.Builder
		b.WriteString("user default on nopass ~* &* +@all\nuser app on #aa ~* +@all\nuser modulo_ro on #bb ~*\n")
		var names []string
		for n := range e.roles {
			names = append(names, n)
		}
		sort.Strings(names)
		for _, n := range names {
			st := "off"
			if e.roles[n].login {
				st = "on"
			}
			fmt.Fprintf(&b, "user %s %s #cc ~*\n", n, st)
		}
		return b.String(), nil
	case reACLSet.MatchString(script):
		m := reACLSet.FindStringSubmatch(script)
		r := e.roles[m[1]]
		if r == nil {
			r = &fakeRole{}
			e.roles[m[1]] = r
		}
		r.login = m[2] == "on"
	case reACLDel.MatchString(script):
		delete(e.roles, reACLDel.FindStringSubmatch(script)[1])
	case reKill.MatchString(script):
		if r := e.roles[reKill.FindStringSubmatch(script)[1]]; r != nil {
			r.sessions = 0
		}
		return "0\n", nil
	}
	return "", nil
}

func (e *fakeEngine) role(name string) *fakeRole {
	e.mu.Lock()
	defer e.mu.Unlock()
	if r := e.roles[name]; r != nil {
		c := *r
		return &c
	}
	return nil
}

type plainSealer struct{}

func (plainSealer) OpenSealed(b []byte, _ string) (secrets.Secret, error) {
	return secrets.NewSecret(string(b)), nil
}

type noLock struct{ mu sync.Mutex }

func (l *noLock) Lock(context.Context, string) (func(), error) {
	l.mu.Lock()
	return l.mu.Unlock, nil
}

// ---- the world

type world struct {
	t      *testing.T
	pool   *pgxpool.Pool
	q      *db.Queries
	s      *Service
	dk     *dockerx.Fake
	eng    *fakeEngine
	routes string
	grants string
	proj   uuid.UUID
	row    db.Database
	now    time.Time
}

func newWorld(t *testing.T, kind string) *world {
	t.Helper()
	pool, _ := testdb.New(t)
	q := db.New(pool)
	owner := testdb.User(t, pool, false)
	proj := testdb.Project(t, pool, "p"+uuid.NewString()[:8])
	testdb.Member(t, pool, proj, owner, "owner")
	ctx := context.Background()
	row, err := q.CreateDatabase(ctx, db.CreateDatabaseParams{
		ProjectID: proj, Slug: "main", Kind: kind, Version: map[string]string{"postgres": "18", "redis": "8"}[kind],
		MemoryMb: 512, CpuMillis: 1000, DiskQuotaMb: 2048, CreatedVia: "panel", CreatedBy: uuid.NullUUID{UUID: owner, Valid: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE databases SET status='ready', sealed_password='\x01', sealed_ro_password='\x01',
		sealed_rw_password='\x01', sealed_admin_password='\x01', key_id='k', image_ref='img' WHERE id=$1`, row.ID); err != nil {
		t.Fatal(err)
	}
	row, _ = q.GetDatabase(ctx, row.ID)
	dk := &dockerx.Fake{}
	dk.Containers = map[string]*dockerx.FakeContainer{row.ContainerName.String: {ID: "db", Running: true, Networks: map[string]bool{}}}
	eng := newEngine()
	rd, gd := t.TempDir(), t.TempDir()
	w, err := routes.NewGatewayWriter(rd, "platform.test")
	if err != nil {
		t.Fatal(err)
	}
	certs := rsaCerts(t, 2048)
	master := filepath.Join(gd, "certs.json")
	if err := os.WriteFile(master, certs, 0o644); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	s := &Service{
		Q: q, Docker: dk, Sealer: plainSealer{}, Locker: &noLock{}, Exec: eng.exec,
		Cfg: config.Config{
			DBGateImage: "ghcr.io/x/modulo-dbgate@sha256:" + strings.Repeat("a", 64), AccessTeamDomain: "team.cloudflareaccess.com",
			AccessAUD: strings.Repeat("b", 64), DBGateHostSuffix: "platform.test", TraefikContainer: "modulo-traefik", TraefikRoutesDir: rd,
		},
		Files: Files{Dir: gd}, Routes: w, Certs: &CertFetcher{Team: "team.cloudflareaccess.com", Master: master},
		AssignSubnet: func(context.Context, uuid.UUID) (int, error) { return 5, nil },
		Sleep:        func(time.Duration) {},
		Now:          func() time.Time { return now },
	}
	return &world{t: t, pool: pool, q: q, s: s, dk: dk, eng: eng, routes: rd, grants: gd, proj: proj, row: row, now: now}
}

// member makes a user with a role, their login (ready, role created) and returns both.
func (w *world) login(email, role, access string) (uuid.UUID, db.DbLogin) {
	w.t.Helper()
	ctx := context.Background()
	uid := testdb.User(w.t, w.pool, false)
	testdb.DropAllow(w.t, w.pool, uid) // the email rule below is this user's only way in
	if _, err := w.pool.Exec(ctx, `UPDATE users SET email=$2, email_verified=true WHERE id=$1`, uid, email); err != nil {
		w.t.Fatal(err)
	}
	if _, err := w.pool.Exec(ctx, `INSERT INTO user_emails (user_id, email, verified) VALUES ($1, $2, true)`, uid, email); err != nil {
		w.t.Fatal(err)
	}
	if _, err := w.pool.Exec(ctx, `INSERT INTO access_rules (kind, match_type, value) VALUES ('allow','email',lower($1)) ON CONFLICT DO NOTHING`, email); err != nil {
		w.t.Fatal(err)
	}
	if role != "" {
		testdb.Member(w.t, w.pool, w.proj, uid, role)
	}
	hex := strings.ReplaceAll(uid.String(), "-", "")
	verifier := goodVerifier
	if w.row.Kind == "redis" {
		verifier = strings.Repeat("ab", 32)
	}
	l, err := w.q.InsertDbLogin(ctx, db.InsertDbLoginParams{
		DatabaseID: w.row.ID, ProjectID: w.proj, UserID: uid, Access: access, RoleName: "ix_" + hex[20:],
		SealedVerifier: []byte(verifier), KeyID: pgtype.Text{String: "k", Valid: true},
	})
	if err != nil {
		w.t.Fatal(err)
	}
	return uid, l
}

func (w *world) job(typ string, payload any, by uuid.UUID) db.Job {
	b, _ := json.Marshal(payload)
	return db.Job{ID: 1, Type: typ, Payload: b, ProjectID: uuid.NullUUID{UUID: w.proj, Valid: true},
		RequestedBy: uuid.NullUUID{UUID: by, Valid: true}, Attempts: 1, MaxAttempts: 5}
}

func (w *world) setup(by uuid.UUID, l db.DbLogin) {
	w.t.Helper()
	if err := w.s.HandleLogin(context.Background(), w.job("db_access_login", contracts.DbLoginPayload{LoginID: l.ID.String()}, by)); err != nil {
		w.t.Fatalf("login: %v", err)
	}
}

// window inserts a requested window that lasts d (negative d: already over).
func (w *world) window(l db.DbLogin, d time.Duration) uuid.UUID {
	w.t.Helper()
	var id uuid.UUID
	// created_at is moved back so an expired window still satisfies the 24 hour CHECK.
	err := w.pool.QueryRow(context.Background(),
		`INSERT INTO db_access_windows (login_id, database_id, created_at, expires_at)
		 VALUES ($1, $2, now() - interval '2 hours', now() + make_interval(secs => $3)) RETURNING id`,
		l.ID, w.row.ID, d.Seconds()).Scan(&id)
	if err != nil {
		w.t.Fatal(err)
	}
	return id
}

func (w *world) open(by, win uuid.UUID) error {
	return w.s.HandleOpen(context.Background(), w.job("db_access_open", contracts.DbWindowPayload{WindowID: win.String()}, by))
}

func (w *world) close(by, win uuid.UUID) error {
	return w.s.HandleClose(context.Background(), w.job("db_access_close", contracts.DbWindowPayload{WindowID: win.String()}, by))
}

func (w *world) winStatus(id uuid.UUID) (string, string) {
	var st string
	var reason *string
	if err := w.pool.QueryRow(context.Background(), `SELECT status, closed_reason FROM db_access_windows WHERE id=$1`, id).Scan(&st, &reason); err != nil {
		w.t.Fatal(err)
	}
	if reason == nil {
		return st, ""
	}
	return st, *reason
}

func (w *world) gatewayUp() bool {
	infos, _ := w.dk.ListByLabel(context.Background(), map[string]string{LabelGateway: w.row.ID.String()})
	return len(infos) > 0
}

func (w *world) routeFile() string { return filepath.Join(w.routes, w.row.GatewayLabel+".yml") }

func (w *world) routeUp() bool { _, err := os.Stat(w.routeFile()); return err == nil }

func (w *world) grantsJSON() string {
	b, err := w.s.Files.ReadGrants(w.row.GatewayLabel)
	if err != nil {
		return ""
	}
	return string(b)
}

func (w *world) requireDown() {
	w.t.Helper()
	if w.gatewayUp() || w.routeUp() {
		w.t.Fatalf("gateway=%v route=%v, want both down", w.gatewayUp(), w.routeUp())
	}
	if _, err := os.Stat(filepath.Join(w.grants, w.row.GatewayLabel)); err == nil {
		w.t.Fatal("grants directory left behind")
	}
}

// ---- the tests

func TestOpenCloseLifecyclePostgres(t *testing.T) {
	w := newWorld(t, "postgres")
	uid, l := w.login("Ann@Example.com", "developer", "read")
	w.setup(uid, l)
	if r := w.eng.role(l.RoleName); r == nil || r.login {
		t.Fatalf("role after set-up: %+v (must exist, disabled)", r)
	}
	win := w.window(l, time.Hour)
	if err := w.open(uid, win); err != nil {
		t.Fatal(err)
	}
	if r := w.eng.role(l.RoleName); r == nil || !r.login || r.until == "" {
		t.Fatalf("role not enabled: %+v", r)
	}
	if !w.gatewayUp() || !w.routeUp() {
		t.Fatal("gateway or route missing while a window is open")
	}
	// The gateway sits on the project network and nowhere else, with no modulo.app label.
	infos, _ := w.dk.ListByLabel(context.Background(), map[string]string{LabelGateway: w.row.ID.String()})
	if len(infos) != 1 || len(infos[0].Networks) != 1 || infos[0].Networks[0] != "proj_"+w.proj.String() {
		t.Fatalf("gateway networks: %+v", infos)
	}
	if _, has := infos[0].Labels[contracts.LabelApp]; has {
		t.Fatal("gateway has an modulo.app label")
	}
	g := w.grantsJSON()
	if !strings.Contains(g, `"email":"ann@example.com"`) || !strings.Contains(g, win.String()) || strings.Contains(g, "SCRAM") {
		t.Fatalf("grants: %s", g)
	}
	// The route is derived from the row alone and names the same host as GATEWAY_HOST.
	rb, _ := os.ReadFile(w.routeFile())
	spec, _ := w.s.BuildGatewaySpec(w.row)
	if !strings.Contains(string(rb), "Host(`"+w.row.GatewayLabel+".platform.test`)") || !strings.Contains(strings.Join(spec.Env, " "), "GATEWAY_HOST="+w.row.GatewayLabel+".platform.test") {
		t.Fatalf("route/host mismatch:\n%s\n%v", rb, spec.Env)
	}
	// Neither file ever holds the verifier.
	certs, _ := os.ReadFile(filepath.Join(w.grants, w.row.GatewayLabel, "certs.json"))
	if strings.Contains(string(certs), "SCRAM") || strings.Contains(g, goodVerifier) {
		t.Fatal("a verifier reached a gateway file")
	}
	// The project network is not removed under a live gateway.
	removed, err := deploy.RemoveProjectNetworkIfUnused(context.Background(), w.dk, w.q, "modulo-traefik", w.proj, uuid.Nil)
	if err != nil || removed {
		t.Fatalf("network removed under a live gateway: %v %v", removed, err)
	}
	// Close: everything goes, the role is disabled.
	if err := w.close(uid, win); err != nil {
		t.Fatal(err)
	}
	if st, reason := w.winStatus(win); st != "closed" || reason != "user" {
		t.Fatalf("window %s %s", st, reason)
	}
	if r := w.eng.role(l.RoleName); r.login {
		t.Fatal("role still enabled after close")
	}
	w.requireDown()
	// A second close and a late open change nothing and do not error.
	if err := w.close(uid, win); err != nil {
		t.Fatal(err)
	}
	if err := w.open(uid, win); err != nil {
		t.Fatal(err)
	}
	w.requireDown()
	if r := w.eng.role(l.RoleName); r.login {
		t.Fatal("a closed window was opened")
	}
	// Reopening works with the same role.
	win2 := w.window(l, time.Hour)
	if err := w.open(uid, win2); err != nil {
		t.Fatal(err)
	}
	if !w.eng.role(l.RoleName).login || !w.gatewayUp() {
		t.Fatal("reopen failed")
	}
	// Audit rows: no verifier, one per event.
	var n int
	_ = w.pool.QueryRow(context.Background(), `SELECT count(*) FROM audit_log WHERE action LIKE 'database.access.%' AND metadata::text ILIKE '%SCRAM%'`).Scan(&n)
	if n != 0 {
		t.Fatal("verifier in audit")
	}
	for _, a := range []string{auditLoginSet, auditWindowOpen, auditWindowClose} {
		_ = w.pool.QueryRow(context.Background(), `SELECT count(*) FROM audit_log WHERE action=$1`, a).Scan(&n)
		if n < 1 {
			t.Errorf("no audit row for %s", a)
		}
	}
}

func TestExpiredWindowNeverOpensAndRetryDoesNotExtend(t *testing.T) {
	w := newWorld(t, "postgres")
	uid, l := w.login("a@example.com", "developer", "read")
	w.setup(uid, l)

	gone := w.window(l, -time.Minute) // time is up, never opened
	if err := w.open(uid, gone); err != nil {
		t.Fatal(err)
	}
	if st, reason := w.winStatus(gone); st != "closed" || reason != "expired" {
		t.Fatalf("expired window: %s %s", st, reason)
	}
	if r := w.eng.role(l.RoleName); r.login || w.gatewayUp() || w.routeUp() {
		t.Fatal("an expired window opened something")
	}

	win := w.window(l, 30*time.Minute)
	if err := w.open(uid, win); err != nil {
		t.Fatal(err)
	}
	var exp1 time.Time
	_ = w.pool.QueryRow(context.Background(), `SELECT expires_at FROM db_access_windows WHERE id=$1`, win).Scan(&exp1)
	until1 := w.eng.role(l.RoleName).until
	g1 := w.grantsJSON()
	time.Sleep(1100 * time.Millisecond)
	if err := w.open(uid, win); err != nil { // the queue retried it
		t.Fatal(err)
	}
	var exp2 time.Time
	_ = w.pool.QueryRow(context.Background(), `SELECT expires_at FROM db_access_windows WHERE id=$1`, win).Scan(&exp2)
	if !exp1.Equal(exp2) || w.eng.role(l.RoleName).until != until1 || w.grantsJSON() != g1 {
		t.Fatal("a retried open moved the expiry")
	}
	// One audit row for the open, however often it ran.
	var n int
	_ = w.pool.QueryRow(context.Background(), `SELECT count(*) FROM audit_log WHERE action=$1 AND metadata->>'window_id'=$2`, auditWindowOpen, win.String()).Scan(&n)
	if n != 1 {
		t.Fatalf("%d open audit rows", n)
	}
	// The time passes: the reaper closes it and takes everything down.
	if _, err := w.pool.Exec(context.Background(), `UPDATE db_access_windows SET expires_at = now() - interval '1 second', created_at = now() - interval '3 hours' WHERE id=$1`, win); err != nil {
		t.Fatal(err)
	}
	if err := w.s.pass(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	if st, reason := w.winStatus(win); st != "closed" || reason != "expired" {
		t.Fatalf("after expiry: %s %s", st, reason)
	}
	if w.eng.role(l.RoleName).login {
		t.Fatal("role still enabled after expiry")
	}
	w.requireDown()
}

func TestCloseRunsBeforeOpen(t *testing.T) {
	w := newWorld(t, "postgres")
	uid, l := w.login("a@example.com", "developer", "read")
	w.setup(uid, l)
	win := w.window(l, time.Hour)
	if err := w.close(uid, win); err != nil { // the close job ran first
		t.Fatal(err)
	}
	if err := w.open(uid, win); err != nil {
		t.Fatal(err)
	}
	if st, _ := w.winStatus(win); st != "closed" {
		t.Fatalf("status %s", st)
	}
	if w.eng.role(l.RoleName).login || w.gatewayUp() || w.routeUp() {
		t.Fatal("a window closed before it opened was opened")
	}
}

func TestNewWindowReplacesTheOld(t *testing.T) {
	w := newWorld(t, "postgres")
	uid, l := w.login("a@example.com", "developer", "read")
	w.setup(uid, l)
	w1 := w.window(l, 30*time.Minute)
	if err := w.open(uid, w1); err != nil {
		t.Fatal(err)
	}
	// The panel, in its own transaction, closes the old window as replaced and
	// inserts the new one. No close job comes for the old one.
	if _, err := w.pool.Exec(context.Background(), `UPDATE db_access_windows SET status='closed', closed_at=now(), closed_reason='replaced' WHERE id=$1`, w1); err != nil {
		t.Fatal(err)
	}
	w2 := w.window(l, 45*time.Minute)
	w.eng.mu.Lock()
	w.eng.roles[l.RoleName].sessions = 2 // the old window's connections
	w.eng.mu.Unlock()
	if err := w.open(uid, w2); err != nil {
		t.Fatal(err)
	}
	g := w.grantsJSON()
	if strings.Contains(g, w1.String()) || !strings.Contains(g, w2.String()) {
		t.Fatalf("grants after replace: %s", g)
	}
	if r := w.eng.role(l.RoleName); !r.login || r.sessions != 0 {
		t.Fatalf("role after replace: %+v (login and the old sessions ended)", r)
	}
	// A late close job for the replaced window must not touch the new one.
	if err := w.close(uid, w1); err != nil {
		t.Fatal(err)
	}
	if st, _ := w.winStatus(w2); st != "open" {
		t.Fatalf("new window %s", st)
	}
	if !w.eng.role(l.RoleName).login || !w.gatewayUp() || !strings.Contains(w.grantsJSON(), w2.String()) {
		t.Fatal("closing the replaced window disabled the new one")
	}
	if st, reason := w.winStatus(w1); st != "closed" || reason != "replaced" {
		t.Fatalf("old window %s %s", st, reason)
	}
}

func TestRoleLostBlockedAndDemoted(t *testing.T) {
	w := newWorld(t, "postgres")
	ctx := context.Background()
	// a write login whose owner is demoted to developer; a read login whose user is blocked;
	// a read login whose user left the project; a login that stays valid.
	adminU, wl := w.login("w@example.com", "admin", "write")
	devU, rl := w.login("r@example.com", "developer", "read")
	goneU, gl := w.login("g@example.com", "developer", "read")
	keepU, kl := w.login("k@example.com", "developer", "read")
	for _, p := range []struct {
		u uuid.UUID
		l db.DbLogin
	}{{adminU, wl}, {devU, rl}, {goneU, gl}, {keepU, kl}} {
		w.setup(p.u, p.l)
	}
	wins := map[string]uuid.UUID{}
	for n, l := range map[string]db.DbLogin{"w": wl, "r": rl, "g": gl, "k": kl} {
		wins[n] = w.window(l, time.Hour)
	}
	for n, l := range map[string]db.DbLogin{"w": wl, "r": rl, "g": gl, "k": kl} {
		u := map[string]uuid.UUID{"w": adminU, "r": devU, "g": goneU, "k": keepU}[n]
		if err := w.open(u, wins[n]); err != nil {
			t.Fatal(err)
		}
		_ = l
	}
	if _, err := w.pool.Exec(ctx, `UPDATE memberships SET role='developer' WHERE user_id=$1`, adminU); err != nil {
		t.Fatal(err)
	}
	if _, err := w.pool.Exec(ctx, `INSERT INTO access_rules (kind, match_type, value) VALUES ('block','email','r@example.com')`); err != nil {
		t.Fatal(err)
	}
	if _, err := w.pool.Exec(ctx, `DELETE FROM memberships WHERE user_id=$1`, goneU); err != nil {
		t.Fatal(err)
	}
	if err := w.s.pass(ctx, false); err != nil {
		t.Fatal(err)
	}
	check := func(l db.DbLogin, reason string, closedReason string, win uuid.UUID) {
		t.Helper()
		got, _ := w.q.GetDbLogin(ctx, l.ID)
		if got.Status != "revoked" || got.RevokedReason.String != reason || got.SealedVerifier != nil {
			t.Fatalf("login %s: %s %q verifier=%v", l.RoleName, got.Status, got.RevokedReason.String, got.SealedVerifier != nil)
		}
		if st, cr := w.winStatus(win); st != "closed" || cr != closedReason {
			t.Fatalf("window %s %s", st, cr)
		}
		if w.eng.role(l.RoleName) != nil {
			t.Fatalf("role %s still exists", l.RoleName)
		}
	}
	check(wl, "role_lost", "role_lost", wins["w"])
	check(rl, "blocked", "blocked", wins["r"])
	check(gl, "role_lost", "role_lost", wins["g"])
	// The one that stays is untouched and still open.
	got, _ := w.q.GetDbLogin(ctx, kl.ID)
	if got.Status != "ready" || !w.eng.role(kl.RoleName).login || !w.gatewayUp() {
		t.Fatal("a valid login was disturbed")
	}
	g := w.grantsJSON()
	if strings.Contains(g, wins["w"].String()) || !strings.Contains(g, wins["k"].String()) {
		t.Fatalf("grants: %s", g)
	}
	// A user who is not on the allowlist at all loses it too (the panel's gate).
	if _, err := w.pool.Exec(ctx, `DELETE FROM access_rules WHERE value='k@example.com'`); err != nil {
		t.Fatal(err)
	}
	if err := w.s.pass(ctx, false); err != nil {
		t.Fatal(err)
	}
	check(kl, "blocked", "blocked", wins["k"])
	w.requireDown()
}

func TestOrphanSweepIsStrict(t *testing.T) {
	w := newWorld(t, "postgres")
	uid, l := w.login("a@example.com", "developer", "read")
	w.setup(uid, l)
	w.eng.mu.Lock()
	for _, n := range []string{"ix_aaaaaaaaaaaa", "ix_bbbbbbbbbbbb"} { // orphans
		w.eng.roles[n] = &fakeRole{login: true}
	}
	for _, n := range []string{"app", "modulo_ro", "modulo_rw", "modulo_admin", "ix_short", "ix_AAAAAAAAAAAA", "ix_aaaaaaaaaaaaa", "postgres"} {
		w.eng.roles[n] = &fakeRole{login: true} // never touched
	}
	w.eng.mu.Unlock()
	if err := w.s.pass(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"ix_aaaaaaaaaaaa", "ix_bbbbbbbbbbbb"} {
		if w.eng.role(n) != nil {
			t.Errorf("orphan %s survived", n)
		}
	}
	for _, n := range []string{"app", "modulo_ro", "modulo_rw", "modulo_admin", "ix_short", "ix_AAAAAAAAAAAA", "ix_aaaaaaaaaaaaa", "postgres", l.RoleName} {
		if w.eng.role(n) == nil {
			t.Errorf("role %s was dropped", n)
		}
	}
	// No script ever named a platform role.
	for _, s := range w.eng.scripts {
		for _, bad := range []string{"modulo_ro", "modulo_rw", "modulo_admin", "ROLE app", " app;"} {
			if strings.Contains(s, bad) {
				t.Fatalf("a script mentions %q:\n%s", bad, s)
			}
		}
	}
}

func TestReaperRepairsGatewayAndRouteAndRedisUsers(t *testing.T) {
	w := newWorld(t, "redis")
	uid, l := w.login("a@example.com", "developer", "read")
	w.setup(uid, l)
	win := w.window(l, time.Hour)
	if err := w.open(uid, win); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	// Redis restarted: runtime-only users are gone.
	w.eng.mu.Lock()
	w.eng.roles = map[string]*fakeRole{}
	w.eng.mu.Unlock()
	// The gateway container and the route file were lost.
	_ = w.dk.RemoveKeepVolumes(ctx, GatewayName(w.row.ID))
	_ = os.Remove(w.routeFile())
	_ = os.Remove(filepath.Join(w.grants, w.row.GatewayLabel, "grants.json"))
	if err := w.s.pass(ctx, false); err != nil {
		t.Fatal(err)
	}
	if r := w.eng.role(l.RoleName); r == nil || !r.login {
		t.Fatalf("redis user not restored on: %+v", r)
	}
	if !w.gatewayUp() || !w.routeUp() || !strings.Contains(w.grantsJSON(), win.String()) {
		t.Fatal("gateway, route or grants not recreated")
	}
	// Restart again with no window: the user comes back OFF, not on.
	if err := w.close(uid, win); err != nil {
		t.Fatal(err)
	}
	w.eng.mu.Lock()
	w.eng.roles = map[string]*fakeRole{}
	w.eng.mu.Unlock()
	if err := w.s.pass(ctx, false); err != nil {
		t.Fatal(err)
	}
	if r := w.eng.role(l.RoleName); r == nil || r.login {
		t.Fatalf("redis user after restart with no window: %+v (want present, off)", r)
	}
	// The spec change (a new image) recreates the gateway on the next pass.
	win2 := w.window(l, time.Hour)
	if err := w.open(uid, win2); err != nil {
		t.Fatal(err)
	}
	first := w.dk.Specs[len(w.dk.Specs)-1].Image
	w.s.Cfg.DBGateImage = "ghcr.io/x/modulo-dbgate@sha256:" + strings.Repeat("c", 64)
	if err := w.s.pass(ctx, false); err != nil {
		t.Fatal(err)
	}
	infos, _ := w.dk.ListByLabel(ctx, map[string]string{LabelGateway: w.row.ID.String()})
	if len(infos) != 1 || infos[0].Image == first {
		t.Fatalf("gateway not recreated: %+v", infos)
	}
}

func TestDatabaseRecreateKeepsWindowWorking(t *testing.T) {
	w := newWorld(t, "postgres")
	uid, l := w.login("a@example.com", "developer", "read")
	w.setup(uid, l)
	win := w.window(l, time.Hour)
	if err := w.open(uid, win); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	// The database container is stopped (a restart in progress): a pass is a quiet no-op.
	w.dk.Containers[w.row.ContainerName.String].Running = false
	if err := w.s.pass(ctx, false); err != nil {
		t.Fatalf("pass with the database down: %v", err)
	}
	if !w.gatewayUp() {
		t.Fatal("the gateway was removed because the database was briefly down")
	}
	// Close while it is down must not be reported done: the role is still enabled.
	if err := w.close(uid, win); err == nil {
		t.Fatal("close succeeded while the role could not be disabled")
	}
	w.dk.Containers[w.row.ContainerName.String].Running = true
	if err := w.close(uid, win); err != nil { // the retry
		t.Fatal(err)
	}
	if w.eng.role(l.RoleName).login {
		t.Fatal("role enabled after the retried close")
	}
	w.requireDown()
}

func TestRevokeAllForDatabase(t *testing.T) {
	w := newWorld(t, "postgres")
	ctx := context.Background()
	uid, l := w.login("a@example.com", "developer", "write")
	if _, err := w.pool.Exec(ctx, `UPDATE memberships SET role='admin' WHERE user_id=$1`, uid); err != nil {
		t.Fatal(err)
	}
	w.setup(uid, l)
	win := w.window(l, time.Hour)
	if err := w.open(uid, win); err != nil {
		t.Fatal(err)
	}
	// A leftover gateway the rows do not know about (an older name).
	w.dk.Containers["modulo-dbgate-leftover00"] = &dockerx.FakeContainer{ID: "x", Running: true, Networks: map[string]bool{"proj_" + w.proj.String(): true},
		Spec: dockerx.ContainerSpec{Name: "modulo-dbgate-leftover00", Labels: map[string]string{LabelGateway: w.row.ID.String(), contracts.LabelProject: w.proj.String()}}}
	if err := w.s.RevokeAll(ctx, w.row.ID.String()); err != nil {
		t.Fatal(err)
	}
	got, _ := w.q.GetDbLogin(ctx, l.ID)
	if got.Status != "revoked" || got.RevokedReason.String != "db_deleted" {
		t.Fatalf("login %s %s", got.Status, got.RevokedReason.String)
	}
	if st, cr := w.winStatus(win); st != "closed" || cr != "db_deleted" {
		t.Fatalf("window %s %s", st, cr)
	}
	w.requireDown()
	if w.eng.role(l.RoleName) != nil {
		t.Fatal("role left behind")
	}
	// Nothing blocks the network removal that database delete does next.
	removed, err := deploy.RemoveProjectNetworkIfUnused(ctx, w.dk, w.q, "modulo-traefik", w.proj, uuid.Nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = removed // the database container itself still exists in this fake; the point is the gateway is gone
	left, _ := w.dk.ListByLabel(ctx, map[string]string{contracts.LabelProject: w.proj.String()})
	if len(left) != 0 {
		t.Fatalf("containers still on the project: %+v", left)
	}
	// Revoking works even when the database cannot be reached (it is going away).
	w2 := newWorld(t, "postgres")
	u2, l2 := w2.login("b@example.com", "developer", "read")
	w2.setup(u2, l2)
	if err := w2.open(u2, w2.window(l2, time.Hour)); err != nil {
		t.Fatal(err)
	}
	w2.dk.Containers[w2.row.ContainerName.String].Running = false
	if err := w2.s.RevokeAll(ctx, w2.row.ID.String()); err != nil {
		t.Fatalf("revoke with the database down: %v", err)
	}
	w2.requireDown()
}

func TestRemoveMustEnd(t *testing.T) {
	w := newWorld(t, "postgres")
	uid, l := w.login("a@example.com", "developer", "read")
	w.setup(uid, l)
	w.dk.Containers[w.row.ContainerName.String].Running = false
	job := w.job("db_access_remove", contracts.DbLoginPayload{LoginID: l.ID.String()}, uid)
	if err := w.s.HandleRemove(context.Background(), job); err == nil {
		t.Fatal("remove with the database down should retry")
	}
	job.Attempts = job.MaxAttempts // the last attempt must finish the row
	if err := w.s.HandleRemove(context.Background(), job); err != nil {
		t.Fatal(err)
	}
	got, _ := w.q.GetDbLogin(context.Background(), l.ID)
	if got.Status != "revoked" || got.SealedVerifier != nil {
		t.Fatalf("login %s", got.Status)
	}
}

// A requester who was blocked, or lost their allow rule, after the job was
// queued gets no login set up, platform admins included. The login row ends
// failed with the fixed text, like a role refusal, and no role is created. An
// allowed user is served, and a blocked owner can still remove their login.
func TestBlockedRequesterIsRefusedAtRunTime(t *testing.T) {
	ctx := context.Background()
	for name, tc := range map[string]struct {
		admin bool
		take  func(w *world, uid uuid.UUID)
	}{
		"blocked":                  {false, func(w *world, uid uuid.UUID) { testdb.Block(w.t, w.pool, uid) }},
		"allow rule removed":       {false, func(w *world, uid uuid.UUID) { testdb.DropAllow(w.t, w.pool, uid) }},
		"blocked platform admin":   {true, func(w *world, uid uuid.UUID) { testdb.Block(w.t, w.pool, uid) }},
		"admin without allow rule": {true, func(w *world, uid uuid.UUID) { testdb.DropAllow(w.t, w.pool, uid) }},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t, "postgres")
			uid, l := w.login("g@example.com", "developer", "read")
			if tc.admin {
				if _, err := w.pool.Exec(ctx, `UPDATE users SET is_platform_admin = true WHERE id=$1`, uid); err != nil {
					t.Fatal(err)
				}
			}
			// login() gave this user an email rule only; give the login rule too so
			// the block / drop below is what changes the outcome.
			if _, err := w.pool.Exec(ctx, `DELETE FROM access_rules WHERE value='g@example.com'`); err != nil {
				t.Fatal(err)
			}
			if _, err := w.pool.Exec(ctx, `INSERT INTO access_rules (kind, match_type, value) SELECT 'allow','github_login',lower(login) FROM users WHERE id=$1`, uid); err != nil {
				t.Fatal(err)
			}
			tc.take(w, uid)
			err := w.s.HandleLogin(ctx, w.job("db_access_login", contracts.DbLoginPayload{LoginID: l.ID.String()}, uid))
			if err == nil || !strings.Contains(err.Error(), "forbidden") {
				t.Fatalf("refused user set up a login: %v", err)
			}
			if w.eng.role(l.RoleName) != nil {
				t.Fatal("a role was created for a refused requester")
			}
			got, _ := w.q.GetDbLogin(ctx, l.ID)
			if got.Status != "failed" {
				t.Fatalf("login status %s", got.Status)
			}
		})
	}
	t.Run("allowed user and allowed admin are served, a blocked owner can still remove", func(t *testing.T) {
		w := newWorld(t, "postgres")
		uid, l := w.login("ok@example.com", "developer", "read")
		w.setup(uid, l)
		aid, al := w.login("adm@example.com", "", "read")
		if _, err := w.pool.Exec(ctx, `UPDATE users SET is_platform_admin = true WHERE id=$1`, aid); err != nil {
			t.Fatal(err)
		}
		w.setup(aid, al)
		testdb.Block(t, w.pool, uid)
		if _, err := w.pool.Exec(ctx, `INSERT INTO access_rules (kind, match_type, value) VALUES ('block','email','ok@example.com')`); err != nil {
			t.Fatal(err)
		}
		if err := w.s.HandleRemove(ctx, w.job("db_access_remove", contracts.DbLoginPayload{LoginID: l.ID.String()}, uid)); err != nil {
			t.Fatalf("a blocked owner could not remove their own login: %v", err)
		}
		if got, _ := w.q.GetDbLogin(ctx, l.ID); got.Status != "revoked" {
			t.Fatalf("login status %s", got.Status)
		}
	})
}

func TestAuthorizationAndWriteGuard(t *testing.T) {
	w := newWorld(t, "postgres")
	ctx := context.Background()
	devU, wl := w.login("d@example.com", "developer", "write") // a developer asking for a write login
	err := w.s.HandleLogin(ctx, w.job("db_access_login", contracts.DbLoginPayload{LoginID: wl.ID.String()}, devU))
	if err == nil || !strings.Contains(err.Error(), "forbidden") {
		t.Fatalf("developer set up a write login: %v", err)
	}
	if w.eng.role(wl.RoleName) != nil {
		t.Fatal("a role was created for a forbidden write login")
	}
	// Somebody else's login needs access_manage.
	_, rl := w.login("r@example.com", "developer", "read")
	err = w.s.HandleLogin(ctx, w.job("db_access_login", contracts.DbLoginPayload{LoginID: rl.ID.String()}, devU))
	if err == nil || !strings.Contains(err.Error(), "forbidden") {
		t.Fatalf("developer set up another user's login: %v", err)
	}
	// A bad verifier marks the login failed and never reaches the database.
	uid, bl := w.login("b@example.com", "developer", "read")
	if _, err := w.pool.Exec(ctx, `UPDATE db_logins SET sealed_verifier = 'md5deadbeef' WHERE id=$1`, bl.ID); err != nil {
		t.Fatal(err)
	}
	before := len(w.eng.scripts)
	err = w.s.HandleLogin(ctx, w.job("db_access_login", contracts.DbLoginPayload{LoginID: bl.ID.String()}, uid))
	if err == nil {
		t.Fatal("bad verifier accepted")
	}
	got, _ := w.q.GetDbLogin(ctx, bl.ID)
	if got.Status != "failed" || len(w.eng.scripts) != before {
		t.Fatalf("status %s, scripts run %d", got.Status, len(w.eng.scripts)-before)
	}
	// The read-only guard refuses a write login.
	adm, al := w.login("a@example.com", "admin", "write")
	if _, err := w.pool.Exec(ctx, `UPDATE databases SET read_only_guard=true WHERE id=$1`, w.row.ID); err != nil {
		t.Fatal(err)
	}
	if err := w.s.HandleLogin(ctx, w.job("db_access_login", contracts.DbLoginPayload{LoginID: al.ID.String()}, adm)); err == nil {
		t.Fatal("write login accepted under the read-only guard")
	}
}

func TestNotConfiguredChangesNothing(t *testing.T) {
	w := newWorld(t, "postgres")
	w.s.Cfg.DBGateImage = ""
	uid, l := w.login("a@example.com", "developer", "read")
	ctx := context.Background()
	for name, err := range map[string]error{
		"login": w.s.HandleLogin(ctx, w.job("db_access_login", contracts.DbLoginPayload{LoginID: l.ID.String()}, uid)),
		"open":  w.s.HandleOpen(ctx, w.job("db_access_open", contracts.DbWindowPayload{WindowID: uuid.NewString()}, uid)),
		"reap":  w.s.HandleReap(ctx, w.job("db_access_reap", struct{}{}, uid)),
	} {
		if err == nil || !strings.Contains(err.Error(), "not configured") {
			t.Errorf("%s: %v", name, err)
		}
	}
	if len(w.eng.scripts) != 0 || w.gatewayUp() || w.routeUp() {
		t.Fatal("something ran with desktop access off")
	}
}
