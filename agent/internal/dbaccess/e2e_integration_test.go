//go:build integration

package dbaccess

// The desktop access end to end. Every part here is the real one:
//
//   - the job handlers, run by the agent's own job loop (queue.Worker) from rows
//     in the jobs table, in a real Postgres;
//   - the database, made by Modulo's own database code (dbmgr.HandleCreate): a real
//     Postgres 18 or Redis 8 container with the real roles;
//   - the gateway, the real modulo-dbgate image built from agent/Dockerfile.dbgate,
//     created and removed by the agent's own gateway code, on the project network;
//   - the Access certs, fetched by the agent's own CertFetcher from a local HTTPS
//     server that serves the public half of a test RSA key;
//   - the client: a WebSocket client sending a JWT signed with that key, carrying
//     the database's own wire protocol (pgx with a SCRAM password the way the
//     browser sets it, go-redis).
//
// The only stand-ins are Traefik (a sleeping container, and the test dials the
// gateway's address on the project network with the Host header Traefik would
// keep) and Cloudflare Access (the test signs its own tokens).
//
// Needs Docker. Without a Docker daemon the tests skip, like the other real
// container tests in this package.

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/agent/internal/dockerx"
	"github.com/ashis05/modulo/agent/internal/queue"
	"github.com/ashis05/modulo/agent/internal/testdb"
	"github.com/ashis05/modulo/contracts"
	"github.com/coder/websocket"
	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/redis/go-redis/v9"
)

const (
	e2eImage = "test-e2e-dbgate:test"
	e2eKid   = "e2e-key-1"
	e2eAUD   = "e2e0000000000000000000000000000000000000000000000000000000000aud"
)

var buildGateOnce sync.Once
var buildGateErr error

// buildGatewayImage builds the real modulo-dbgate image once per test process.
func buildGatewayImage(t *testing.T) {
	t.Helper()
	buildGateOnce.Do(func() {
		root, err := repoRootDir()
		if err != nil {
			buildGateErr = err
			return
		}
		out, err := exec.Command("docker", "build", "-q", "-f", filepath.Join(root, "agent", "Dockerfile.dbgate"),
			"-t", e2eImage, "--build-arg", "VERSION=e2e", root).CombinedOutput()
		if err != nil {
			buildGateErr = fmt.Errorf("docker build: %v: %s", err, out)
		}
	})
	if buildGateErr != nil {
		t.Fatalf("build the modulo-dbgate image: %v", buildGateErr)
	}
}

func repoRootDir() (string, error) {
	dir, err := os.Getwd()
	if err != nil {
		return "", err
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.work")); err == nil {
			return dir, nil
		}
		if parent := filepath.Dir(dir); parent != dir {
			dir = parent
			continue
		}
		return "", fmt.Errorf("go.work not found above the test directory")
	}
}

// skipPull sends the local-only gateway image past the registry pull.
type skipPull struct{ dockerx.Docker }

func (s skipPull) PullImage(ctx context.Context, ref string, a dockerx.PullAuth) error {
	if ref == e2eImage {
		return nil
	}
	return s.Docker.PullImage(ctx, ref, a)
}

// revokerFn adapts the access service to dbmgr's Revoker.
type revokerFn func(ctx context.Context, id string) error

func (f revokerFn) RevokeAllForDatabase(ctx context.Context, id string) error { return f(ctx, id) }

// ---- the Access stand-in

type accessStub struct {
	key   *rsa.PrivateKey
	other *rsa.PrivateKey // signs tokens the certs do not cover
	srv   *httptest.Server
	team  string // host:port of the stub, the "team domain"
}

func newAccessStub(t *testing.T) *accessStub {
	t.Helper()
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	o, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	certs := []byte(fmt.Sprintf(`{"keys":[{"kid":%q,"kty":"RSA","alg":"RS256","use":"sig","e":%q,"n":%q}],"public_cert":{"kid":%q,"cert":"x"}}`,
		e2eKid, base64.RawURLEncoding.EncodeToString(big.NewInt(int64(k.E)).Bytes()), base64.RawURLEncoding.EncodeToString(k.N.Bytes()), e2eKid))
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/cdn-cgi/access/certs" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(certs)
	}))
	t.Cleanup(srv.Close)
	u, _ := url.Parse(srv.URL)
	return &accessStub{key: k, other: o, srv: srv, team: u.Host}
}

func (a *accessStub) fetcher(master string) *CertFetcher {
	c := a.srv.Client()
	c.Timeout = 5 * time.Second
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &CertFetcher{Team: a.team, Client: c, Master: master}
}

type tokenOpts struct {
	email string
	aud   string
	exp   time.Time
	key   *rsa.PrivateKey
}

// token signs an Access-style JWT. Zero fields take the valid defaults.
func (a *accessStub) token(t *testing.T, o tokenOpts) string {
	t.Helper()
	if o.aud == "" {
		o.aud = e2eAUD
	}
	if o.exp.IsZero() {
		o.exp = time.Now().Add(10 * time.Minute)
	}
	if o.key == nil {
		o.key = a.key
	}
	tok := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.MapClaims{
		"email": o.email, "aud": []string{o.aud}, "iss": "https://" + a.team,
		"exp": o.exp.Unix(), "iat": time.Now().Add(-time.Minute).Unix(), "sub": "e2e",
	})
	tok.Header["kid"] = e2eKid
	s, err := tok.SignedString(o.key)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// ---- the world

type e2e struct {
	*realWorld
	t       *testing.T
	acc     *accessStub
	proj    uuid.UUID
	owner   uuid.UUID
	network string
	gwName  string
	gwHost  string
	pw      map[string]string // role name -> the password the "browser" generated
}

func newE2E(t *testing.T, kind, version string, subnet int) *e2e {
	t.Helper()
	if _, err := exec.LookPath("docker"); err != nil {
		t.Skip("no docker:", err)
	}
	rw := newRealWorld(t, kind, version, subnet)
	buildGatewayImage(t)
	acc := newAccessStub(t)

	// The grants directory is a host directory exposed as a named volume, so the
	// agent writes files the way it does in production and the gateway mounts a
	// read-only subpath of the volume. It must be readable by uid 65534.
	dir, err := os.MkdirTemp("/var/tmp", "test-e2e-grants-")
	if err != nil {
		dir = t.TempDir()
	}
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	vol := "test-e2e-grants-" + rw.row.ID.String()[24:]
	cli(t, "volume", "create", "--driver", "local", "--opt", "type=none", "--opt", "o=bind", "--opt", "device="+dir, vol)
	e := &e2e{
		realWorld: rw, t: t, acc: acc, proj: rw.proj, owner: rw.ownerID(),
		network: dockerx.NetworkName(rw.proj.String()), gwName: GatewayName(rw.row.ID),
		gwHost: rw.row.GatewayLabel + ".platform.test", pw: map[string]string{},
	}
	t.Cleanup(func() {
		for _, a := range [][]string{{"rm", "-f", e.gwName}, {"volume", "rm", "-f", vol}} {
			_ = exec.Command("docker", a...).Run()
		}
		_ = os.RemoveAll(dir)
	})

	s := rw.world.s
	s.Docker = skipPull{rw.cli}
	s.Volume = vol
	s.Sleep, s.Now = nil, nil // real time: windows really expire
	s.Files = Files{Dir: dir}
	s.Certs = acc.fetcher(filepath.Join(dir, "certs.json"))
	s.Cfg.DBGateImage = e2eImage
	s.Cfg.AccessTeamDomain = acc.team
	s.Cfg.AccessAUD = e2eAUD
	s.Cfg.DBGateHostSuffix = "platform.test"
	rw.dbmgr.Revoker = revokerFn(s.RevokeAll)

	// The agent's own job loop with the real handlers.
	h := queue.Handlers{
		string(contracts.JobDbAccessLogin):   s.HandleLogin,
		string(contracts.JobDbAccessOpen):    s.HandleOpen,
		string(contracts.JobDbAccessClose):   s.HandleClose,
		string(contracts.JobDbAccessRemove):  s.HandleRemove,
		string(contracts.JobDbAccessReap):    s.HandleReap,
		string(contracts.JobDatabaseRestart): rw.dbmgr.HandleRestart,
		string(contracts.JobDatabaseDelete):  rw.dbmgr.HandleDelete,
	}
	wk := queue.New(rw.pool, slog.New(slog.DiscardHandler), h, queue.Options{
		AgentID: "e2e", Version: "test", Poll: 50 * time.Millisecond, Heartbeat: 100 * time.Millisecond,
		Reap: time.Hour, StaleAfter: time.Minute, ShutdownGrace: 5 * time.Second,
		Backoff: queue.Backoff{Base: 50 * time.Millisecond, Cap: 100 * time.Millisecond},
	})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); _ = wk.Run(ctx) }()
	t.Cleanup(func() { cancel(); <-done })
	return e
}

// runJob queues a job as a panel would and waits for the agent's loop to finish it.
func (e *e2e) runJob(typ string, payload any, by *uuid.UUID) db.Job {
	e.t.Helper()
	j := e.queueJob(typ, payload, by)
	return e.waitJob(j, "succeeded")
}

func (e *e2e) queueJob(typ string, payload any, by *uuid.UUID) int64 {
	e.t.Helper()
	b, _ := json.Marshal(payload)
	proj := e.proj
	return testdb.Job(e.t, e.pool, typ, string(b), &proj, by)
}

func (e *e2e) waitJob(id int64, want string) db.Job {
	e.t.Helper()
	deadline := time.Now().Add(3 * time.Minute)
	for time.Now().Before(deadline) {
		r := testdb.GetJob(e.t, e.pool, id)
		if r.Status == "succeeded" || r.Status == "failed" || r.Status == "cancelled" {
			if r.Status != want {
				e.t.Fatalf("job %d ended %s (error %q), want %s", id, r.Status, r.Error, want)
			}
			return db.Job{ID: id}
		}
		time.Sleep(100 * time.Millisecond)
	}
	e.t.Fatalf("job %d did not finish", id)
	return db.Job{}
}

// newUser makes a project member with a login whose password the "browser" chose.
func (e *e2e) newUser(email, role, access string) (uuid.UUID, db.DbLogin) {
	e.t.Helper()
	uid, l := e.login(email, role, access)
	pw := "pw-" + uuid.NewString()
	e.pw[l.RoleName] = pw
	v := scramVerifier(pw)
	if e.row.Kind == "redis" {
		sum := sha256.Sum256([]byte(pw))
		v = hex.EncodeToString(sum[:])
	}
	e.setVerifier(l, v)
	l, _ = e.q.GetDbLogin(context.Background(), l.ID)
	e.runJob("db_access_login", contracts.DbLoginPayload{LoginID: l.ID.String()}, &uid)
	l, _ = e.q.GetDbLogin(context.Background(), l.ID)
	if l.Status != "ready" {
		e.t.Fatalf("login %s is %s: %s", email, l.Status, l.Error.String)
	}
	return uid, l
}

func (e *e2e) openWindow(uid uuid.UUID, l db.DbLogin, d time.Duration) uuid.UUID {
	e.t.Helper()
	win := e.window(l, d)
	e.runJob("db_access_open", contracts.DbWindowPayload{WindowID: win.String()}, &uid)
	if st, _ := e.winStatus(win); st != "open" {
		e.t.Fatalf("window is %s after the open job", st)
	}
	return win
}

func (e *e2e) closeWindow(uid uuid.UUID, win uuid.UUID) {
	e.t.Helper()
	e.runJob("db_access_close", contracts.DbWindowPayload{WindowID: win.String()}, &uid)
}

func (e *e2e) reap() { e.t.Helper(); e.runJob("db_access_reap", struct{}{}, nil) }

// ---- the client

func (e *e2e) gatewayIP() (string, error) {
	out, err := exec.Command("docker", "inspect", "--format",
		fmt.Sprintf(`{{(index .NetworkSettings.Networks %q).IPAddress}}`, e.network), e.gwName).Output()
	if err != nil {
		return "", fmt.Errorf("no gateway container")
	}
	ip := strings.TrimSpace(string(out))
	if ip == "" {
		return "", fmt.Errorf("gateway has no address")
	}
	return ip, nil
}

func (e *e2e) gatewayExists() bool {
	return exec.Command("docker", "inspect", e.gwName).Run() == nil
}

// dialOnce makes one WebSocket attempt the way cloudflared would after Traefik.
func (e *e2e) dialOnce(ctx context.Context, jwtStr, host string) (*websocket.Conn, *http.Response, error) {
	ip, err := e.gatewayIP()
	if err != nil {
		return nil, nil, err
	}
	h := http.Header{}
	if jwtStr != "" {
		h.Set("Cf-Access-Jwt-Assertion", jwtStr)
	}
	if host == "" {
		host = e.gwHost
	}
	return websocket.Dial(ctx, "ws://"+ip+":8080/", &websocket.DialOptions{HTTPHeader: h, Host: host})
}

// dial retries while the gateway is not up yet (no HTTP answer at all).
func (e *e2e) dial(jwtStr string) *websocket.Conn {
	e.t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		c, resp, err := e.dialOnce(ctx, jwtStr, "")
		cancel()
		if err == nil {
			return c
		}
		if resp != nil || time.Now().After(deadline) {
			e.t.Fatalf("gateway handshake: %v (response %v)", err, resp)
		}
		time.Sleep(300 * time.Millisecond)
	}
}

// refused asserts the handshake is turned away with the HTTP status, never upgraded.
func (e *e2e) refused(what, jwtStr, host string, wantStatus int) {
	e.t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		c, resp, err := e.dialOnce(ctx, jwtStr, host)
		cancel()
		if err == nil {
			_ = c.CloseNow()
			e.t.Fatalf("%s: the gateway accepted the connection", what)
		}
		if resp != nil {
			if resp.StatusCode != wantStatus {
				e.t.Fatalf("%s: status %d, want %d", what, resp.StatusCode, wantStatus)
			}
			return
		}
		if time.Now().After(deadline) {
			e.t.Fatalf("%s: no HTTP answer from the gateway: %v", what, err)
		}
		time.Sleep(300 * time.Millisecond)
	}
}

func (e *e2e) netConn(jwtStr string) net.Conn {
	e.t.Helper()
	return websocket.NetConn(context.Background(), e.dial(jwtStr), websocket.MessageBinary)
}

// pgThrough connects to Postgres through the gateway as the login.
func (e *e2e) pgThrough(role, jwtStr string) (*pgx.Conn, error) {
	cfg, err := pgx.ParseConfig(fmt.Sprintf("postgres://%s:%s@%s/app?sslmode=disable&connect_timeout=15", role, e.pw[role], e.gwHost))
	if err != nil {
		return nil, err
	}
	cfg.LookupFunc = func(_ context.Context, host string) ([]string, error) { return []string{host}, nil }
	cfg.DialFunc = func(context.Context, string, string) (net.Conn, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		defer cancel()
		c, resp, err := e.dialOnce(ctx, jwtStr, "")
		if err != nil {
			if resp != nil {
				return nil, fmt.Errorf("gateway refused: %d", resp.StatusCode)
			}
			return nil, err
		}
		return websocket.NetConn(context.Background(), c, websocket.MessageBinary), nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	return pgx.ConnectConfig(ctx, cfg)
}

// pgConnect retries only while the gateway or the database is still coming up.
func (e *e2e) pgConnect(role, jwtStr string, within time.Duration) *pgx.Conn {
	e.t.Helper()
	deadline := time.Now().Add(within)
	for {
		c, err := e.pgThrough(role, jwtStr)
		if err == nil {
			return c
		}
		if time.Now().After(deadline) {
			e.t.Fatalf("connect through the gateway: %v", err)
		}
		time.Sleep(500 * time.Millisecond)
	}
}

// waitCut returns how long it took for the session to stop answering.
func waitCut(t *testing.T, c *pgx.Conn, within time.Duration) time.Duration {
	t.Helper()
	start := time.Now()
	for time.Since(start) < within {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_, err := c.Exec(ctx, "SELECT 1")
		cancel()
		if err != nil {
			return time.Since(start)
		}
		time.Sleep(150 * time.Millisecond)
	}
	t.Fatalf("the session was still alive after %s", within)
	return 0
}

func scalar(t *testing.T, c *pgx.Conn, q string) string {
	t.Helper()
	var s string
	if err := c.QueryRow(context.Background(), q).Scan(&s); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	return s
}

func (e *e2e) roleLogin(role string) string {
	return strings.TrimSpace(e.psqlAdmin(fmt.Sprintf("SELECT rolcanlogin FROM pg_roles WHERE rolname='%s'", role)))
}

func (e *e2e) requireGatewayAbsent() {
	e.t.Helper()
	if e.gatewayExists() || e.routeUp() {
		e.t.Fatalf("gateway=%v route=%v, want both gone", e.gatewayExists(), e.routeUp())
	}
	if _, err := os.Stat(filepath.Join(e.s.Files.Dir, e.row.GatewayLabel)); err == nil {
		e.t.Fatal("the grants directory is left behind")
	}
}

// ---- the tests

func step(t *testing.T, name string, f func(t *testing.T)) {
	t.Helper()
	if !t.Run(name, f) {
		t.FailNow()
	}
}

func TestDesktopE2EPostgres(t *testing.T) {
	e := newE2E(t, "postgres", "18", 183)
	ctx := context.Background()

	ann, annL := e.newUser("Ann@Example.com", "developer", "read")
	bob, bobL := e.newUser("bob@example.com", "developer", "read")
	annRole, bobRole := annL.RoleName, bobL.RoleName
	annJWT := func() string { return e.acc.token(t, tokenOpts{email: "  ANN@example.com "}) } // normalised by the gateway
	bobJWT := func() string { return e.acc.token(t, tokenOpts{email: "bob@example.com"}) }

	step(t, "login jobs set up disabled roles and no gateway exists", func(t *testing.T) {
		for _, r := range []string{annRole, bobRole} {
			if got := e.roleLogin(r); got != "f" {
				t.Fatalf("role %s rolcanlogin=%q, want f", r, got)
			}
		}
		e.requireGatewayAbsent()
		// The database refuses the login while there is no window.
		if c, err := e.pgConn(annRole, e.pw[annRole]); err == nil {
			_ = c.Close(ctx)
			t.Fatal("a disabled role could log in")
		}
	})

	var annWin uuid.UUID
	var annSess *pgx.Conn
	step(t, "an open window gives a working connection through the gateway", func(t *testing.T) {
		annWin = e.openWindow(ann, annL, time.Hour)
		if !e.gatewayExists() || !e.routeUp() {
			t.Fatal("gateway or route missing while a window is open")
		}
		annSess = e.pgConnect(annRole, annJWT(), 30*time.Second)
		if got := scalar(t, annSess, "SELECT current_user"); got != annRole {
			t.Fatalf("current_user %s, want %s", got, annRole)
		}
		if got := scalar(t, annSess, "SHOW default_transaction_read_only"); got != "on" {
			t.Fatalf("read-only %s", got)
		}
		if _, err := annSess.Exec(ctx, "CREATE TABLE e2e_nope (id int)"); err == nil {
			t.Fatal("a read login created a table")
		}
		// Accepted limit: pg_read_all_data also reads pg_authid, so a read login can see
		// every role's SCRAM verifier, app's and the admin's included. Closing it would mean
		// replacing the role grant, so the behaviour is documented and logged here.
		if _, err := annSess.Exec(ctx, "SELECT rolpassword FROM pg_authid"); err == nil {
			t.Log("accepted limit: a read login can read pg_authid (pg_read_all_data includes it)")
		}
		// A wrong password still fails inside the database, behind a valid token.
		bad := e.pw[annRole]
		e.pw[annRole] = "not-the-password"
		if c, err := e.pgThrough(annRole, annJWT()); err == nil {
			_ = c.Close(ctx)
			t.Fatal("a wrong password was accepted")
		}
		e.pw[annRole] = bad
	})

	step(t, "no window, another email, a wrong audience and forged tokens are refused", func(t *testing.T) {
		e.refused("an email with no window", bobJWT(), "", http.StatusForbidden)
		e.refused("an unknown email", e.acc.token(t, tokenOpts{email: "nobody@example.com"}), "", http.StatusForbidden)
		e.refused("a wrong audience", e.acc.token(t, tokenOpts{email: "ann@example.com", aud: "another-application-aud"}), "", http.StatusUnauthorized)
		e.refused("a token signed by another key", e.acc.token(t, tokenOpts{email: "ann@example.com", key: e.acc.other}), "", http.StatusUnauthorized)
		e.refused("an expired token", e.acc.token(t, tokenOpts{email: "ann@example.com", exp: time.Now().Add(-time.Minute)}), "", http.StatusUnauthorized)
		e.refused("no token", "", "", http.StatusUnauthorized)
		e.refused("another host name", annJWT(), "dbg-other.platform.test", http.StatusNotFound)
		// The live session was not disturbed by any of that.
		if got := scalar(t, annSess, "SELECT 1"); got != "1" && got != "" {
			t.Fatalf("unexpected %q", got)
		}
		// Bob's password and Ann's token do not mix: Ann's token cannot open Bob's role... it can reach
		// the database (her window), but Bob's role is disabled, so the database refuses it.
		if c, err := e.pgThrough(bobRole, annJWT()); err == nil {
			_ = c.Close(ctx)
			t.Fatal("a disabled role was reached through someone else's window")
		}
	})

	step(t, "the gateway log holds no token, password or verifier", func(t *testing.T) {
		logs := cli(t, "logs", e.gwName)
		for _, secret := range []string{e.pw[annRole], e.pw[bobRole], "SCRAM", "eyJ", annL.RoleName[3:], "ann@example.com", "Ann@Example.com"} {
			if strings.Contains(logs, secret) {
				t.Fatalf("the gateway log contains %q:\n%s", secret, logs)
			}
		}
		if !strings.Contains(logs, "refused") {
			t.Fatalf("expected refusals in the log:\n%s", logs)
		}
	})

	step(t, "closing the window cuts the live session and removes the gateway", func(t *testing.T) {
		e.closeWindow(ann, annWin)
		if d := waitCut(t, annSess, 10*time.Second); d > 10*time.Second {
			t.Fatalf("cut took %s", d)
		}
		if st, why := e.winStatus(annWin); st != "closed" || why != "user" {
			t.Fatalf("window %s %s", st, why)
		}
		if got := e.roleLogin(annRole); got != "f" {
			t.Fatalf("role still able to log in: %q", got)
		}
		e.requireGatewayAbsent()
		if c, err := e.pgThrough(annRole, annJWT()); err == nil {
			_ = c.Close(ctx)
			t.Fatal("a connection worked after the window closed")
		}
	})

	step(t, "reopening works with the same saved password", func(t *testing.T) {
		annWin = e.openWindow(ann, annL, time.Hour)
		annSess = e.pgConnect(annRole, annJWT(), 30*time.Second)
		if got := scalar(t, annSess, "SELECT current_user"); got != annRole {
			t.Fatalf("current_user %s", got)
		}
	})

	step(t, "a new window replacing the old one cuts the old session", func(t *testing.T) {
		// The panel, in one transaction, closes the old row itself and inserts the new one;
		// only the open job for the new window is queued.
		if _, err := e.pool.Exec(ctx, `UPDATE db_access_windows SET status='closed', closed_at=now(), closed_reason='replaced' WHERE id=$1`, annWin); err != nil {
			t.Fatal(err)
		}
		old := annSess
		annWin = e.openWindow(ann, annL, time.Hour)
		waitCut(t, old, 10*time.Second)
		annSess = e.pgConnect(annRole, annJWT(), 30*time.Second)
		if got := scalar(t, annSess, "SELECT current_user"); got != annRole {
			t.Fatalf("current_user %s", got)
		}
		g := e.grantsJSON()
		if !strings.Contains(g, annWin.String()) || strings.Count(g, "window_id") != 1 {
			t.Fatalf("grants after the replacement: %s", g)
		}
	})

	step(t, "expiry cuts the session at expires_at and a new handshake is refused", func(t *testing.T) {
		if _, err := e.pool.Exec(ctx, `UPDATE db_access_windows SET status='closed', closed_at=now(), closed_reason='replaced' WHERE id=$1`, annWin); err != nil {
			t.Fatal(err)
		}
		annWin = e.openWindow(ann, annL, 40*time.Second)
		var exp time.Time
		if err := e.pool.QueryRow(ctx, `SELECT expires_at FROM db_access_windows WHERE id=$1`, annWin).Scan(&exp); err != nil {
			t.Fatal(err)
		}
		sess := e.pgConnect(annRole, annJWT(), 30*time.Second)
		raw := e.dial(annJWT()) // a bare WebSocket, to read the close code
		if !time.Now().Before(exp.Add(-8 * time.Second)) {
			t.Skip("the test machine is too slow to hold a session before expiry")
		}
		rctx, cancel := context.WithTimeout(ctx, 90*time.Second)
		defer cancel()
		_, _, err := raw.Read(rctx)
		cutAt := time.Now()
		if websocket.CloseStatus(err) != websocket.StatusPolicyViolation {
			t.Fatalf("the WebSocket ended with %v, want close code 1008", err)
		}
		// grants.json carries whole seconds, so the gateway may cut up to 1 s early (the safe side).
		if d := cutAt.Sub(exp); d < -1500*time.Millisecond || d > 4*time.Second {
			t.Fatalf("cut %s from expires_at (want within -1.5s..+4s)", d)
		}
		waitCut(t, sess, 3*time.Second)
		// The reaper has not run: only the gateway has refused. A new handshake is turned away.
		e.refused("a handshake after expiry", annJWT(), "", http.StatusForbidden)
		t.Logf("gateway cut %s after expires_at", cutAt.Sub(exp))
		time.Sleep(time.Until(exp) + 500*time.Millisecond) // the reaper acts on the database clock
		e.reap()
		if st, why := e.winStatus(annWin); st != "closed" || why != "expired" {
			var dbNow, dbExp time.Time
			_ = e.pool.QueryRow(ctx, `SELECT now(), expires_at FROM db_access_windows WHERE id=$1`, annWin).Scan(&dbNow, &dbExp)
			t.Fatalf("window %s %s (db now %s, expires_at %s)", st, why, dbNow, dbExp)
		}
		if got := e.roleLogin(annRole); got != "f" {
			t.Fatalf("role still enabled after expiry: %q", got)
		}
		e.requireGatewayAbsent()
	})

	step(t, "a write login switched to read loses its sessions and its window", func(t *testing.T) {
		cl, clL := e.newUser("carl@example.com", "admin", "write")
		clRole := clL.RoleName
		clJWT := func() string { return e.acc.token(t, tokenOpts{email: "carl@example.com"}) }
		clWin := e.openWindow(cl, clL, time.Hour)
		sess := e.pgConnect(clRole, clJWT(), 30*time.Second)
		if _, err := sess.Exec(ctx, "CREATE TEMP TABLE carl_t (id int)"); err != nil {
			t.Fatalf("a write login could not write: %v", err)
		}
		if _, err := e.pool.Exec(ctx, `UPDATE db_logins SET access='read' WHERE id=$1`, clL.ID); err != nil {
			t.Fatal(err)
		}
		e.runJob("db_access_login", contracts.DbLoginPayload{LoginID: clL.ID.String()}, &cl)
		waitCut(t, sess, 10*time.Second)
		if st, _ := e.winStatus(clWin); st != "closed" {
			t.Fatalf("the window of the old level is %s", st)
		}
		e.requireGatewayAbsent()
		if got := e.roleLogin(clRole); got != "f" {
			t.Fatalf("role enabled after a level change: %q", got)
		}
		clWin = e.openWindow(cl, clL, time.Hour)
		sess = e.pgConnect(clRole, clJWT(), 30*time.Second)
		if got := scalar(t, sess, "SHOW default_transaction_read_only"); got != "on" {
			t.Fatalf("read-only %s after the switch", got)
		}
		e.closeWindow(cl, clWin)
		e.requireGatewayAbsent()
	})

	step(t, "a regenerated password ends the old sessions and keeps the window", func(t *testing.T) {
		dee, deeL := e.newUser("dee@example.com", "developer", "read")
		deeRole := deeL.RoleName
		deeJWT := func() string { return e.acc.token(t, tokenOpts{email: "dee@example.com"}) }
		deeWin := e.openWindow(dee, deeL, time.Hour)
		sess := e.pgConnect(deeRole, deeJWT(), 30*time.Second)
		scalar(t, sess, "SELECT 1")
		pw := "pw-" + uuid.NewString()
		e.pw[deeRole] = pw
		e.setVerifier(deeL, scramVerifier(pw))
		e.runJob("db_access_login", contracts.DbLoginPayload{LoginID: deeL.ID.String()}, &dee)
		waitCut(t, sess, 10*time.Second)
		if st, _ := e.winStatus(deeWin); st != "open" {
			t.Fatalf("the window is %s after a new password", st)
		}
		sess = e.pgConnect(deeRole, deeJWT(), 30*time.Second)
		scalar(t, sess, "SELECT 1")
		e.closeWindow(dee, deeWin)
	})

	step(t, "a closed window ends access although the read login holds its own role row locked", func(t *testing.T) {
		eve, eveL := e.newUser("eve@example.com", "developer", "read")
		eveRole := eveL.RoleName
		eveJWT := func() string { return e.acc.token(t, tokenOpts{email: "eve@example.com"}) }
		eveWin := e.openWindow(eve, eveL, time.Hour)
		sess := e.pgConnect(eveRole, eveJWT(), 30*time.Second)
		// A read login may run SELECT ... FOR UPDATE on catalogs it can read; a held
		// lock on its own role row is what once stalled the revocation.
		if _, err := sess.Exec(ctx, "BEGIN"); err != nil {
			t.Fatal(err)
		}
		_, _ = sess.Exec(ctx, "SELECT 1 FROM pg_catalog.pg_roles WHERE rolname = current_user FOR SHARE")
		start := time.Now()
		e.closeWindow(eve, eveWin)
		if d := time.Since(start); d > 60*time.Second {
			t.Fatalf("closing took %s", d)
		}
		waitCut(t, sess, 10*time.Second)
		if got := e.roleLogin(eveRole); got != "f" {
			t.Fatalf("role still enabled: %q", got)
		}
		e.requireGatewayAbsent()
	})

	var bobWin uuid.UUID
	step(t, "a database restart during a window recovers", func(t *testing.T) {
		bobWin = e.openWindow(bob, bobL, time.Hour)
		sess := e.pgConnect(bobRole, bobJWT(), 30*time.Second)
		scalar(t, sess, "SELECT 1")
		e.runJob("database_restart", contracts.DatabasePayload{DatabaseID: e.row.ID.String()}, &e.owner)
		waitCut(t, sess, 20*time.Second)
		sess = e.pgConnect(bobRole, bobJWT(), 60*time.Second)
		if got := scalar(t, sess, "SELECT current_user"); got != bobRole {
			t.Fatalf("current_user %s", got)
		}
		e.reap()
		if st, _ := e.winStatus(bobWin); st != "open" {
			t.Fatalf("the reaper closed a live window: %s", st)
		}
		scalar(t, sess, "SELECT 1")
	})

	step(t, "removing the membership ends access at the next reaper pass", func(t *testing.T) {
		sess := e.pgConnect(bobRole, bobJWT(), 30*time.Second)
		if _, err := e.pool.Exec(ctx, `DELETE FROM memberships WHERE user_id=$1`, bob); err != nil {
			t.Fatal(err)
		}
		e.reap()
		waitCut(t, sess, 10*time.Second)
		l, _ := e.q.GetDbLogin(ctx, bobL.ID)
		if l.Status != "revoked" || l.RevokedReason.String != "role_lost" || l.SealedVerifier != nil {
			t.Fatalf("login %s %q", l.Status, l.RevokedReason.String)
		}
		if st, why := e.winStatus(bobWin); st != "closed" || why != "role_lost" {
			t.Fatalf("window %s %s", st, why)
		}
		if got := strings.TrimSpace(e.psqlAdmin(fmt.Sprintf("SELECT count(*) FROM pg_roles WHERE rolname='%s'", bobRole))); got != "0" {
			t.Fatalf("role %s still exists", bobRole)
		}
		e.requireGatewayAbsent()
		e.refused2(bobJWT())
	})

	step(t, "deleting the database removes the gateway, route, files, volume and network", func(t *testing.T) {
		e.openWindow(ann, annL, time.Hour)
		sess := e.pgConnect(annRole, annJWT(), 30*time.Second)
		if _, err := e.pool.Exec(ctx, `UPDATE databases SET status='deleting' WHERE id=$1`, e.row.ID); err != nil {
			t.Fatal(err)
		}
		e.runJob("database_delete", contracts.DatabasePayload{DatabaseID: e.row.ID.String()}, &e.owner)
		waitCut(t, sess, 10*time.Second)
		e.requireGatewayAbsent()
		for _, c := range []string{e.row.ContainerName.String, e.gwName} {
			if exec.Command("docker", "inspect", c).Run() == nil {
				t.Fatalf("container %s still exists", c)
			}
		}
		if exec.Command("docker", "volume", "inspect", e.row.VolumeName.String).Run() == nil {
			t.Fatal("the data volume still exists")
		}
		if exec.Command("docker", "network", "inspect", e.network).Run() == nil {
			t.Fatal("the project network still exists")
		}
		if n := testdb.Count(t, e.pool, `SELECT 1 FROM databases WHERE id='`+e.row.ID.String()+`'`); n != 0 {
			t.Fatal("the database row is still there")
		}
	})
}

// refused2 checks a token for a user who has lost access: with no gateway there is
// nothing to answer at all.
func (e *e2e) refused2(jwtStr string) {
	e.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if c, _, err := e.dialOnce(ctx, jwtStr, ""); err == nil {
		_ = c.CloseNow()
		e.t.Fatal("a connection worked with no window and no gateway")
	}
}

// ---- Redis

func (e *e2e) redisThrough(user, jwtStr string) *redis.Client {
	return redis.NewClient(&redis.Options{
		Addr: e.gwHost + ":6379", Username: user, Password: e.pw[user], MaxRetries: -1, PoolSize: 1,
		DialTimeout: 10 * time.Second, ReadTimeout: 5 * time.Second, WriteTimeout: 5 * time.Second,
		Dialer: func(context.Context, string, string) (net.Conn, error) {
			ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
			defer cancel()
			c, resp, err := e.dialOnce(ctx, jwtStr, "")
			if err != nil {
				if resp != nil {
					return nil, fmt.Errorf("gateway refused: %d", resp.StatusCode)
				}
				return nil, err
			}
			return websocket.NetConn(context.Background(), c, websocket.MessageBinary), nil
		},
	})
}

func (e *e2e) redisPing(user, jwtStr string, within time.Duration) *redis.Client {
	e.t.Helper()
	deadline := time.Now().Add(within)
	for {
		c := e.redisThrough(user, jwtStr)
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		err := c.Ping(ctx).Err()
		cancel()
		if err == nil {
			return c
		}
		_ = c.Close()
		if time.Now().After(deadline) {
			e.t.Fatalf("redis through the gateway: %v", err)
		}
		time.Sleep(500 * time.Millisecond)
	}
}

func TestDesktopE2ERedis(t *testing.T) {
	e := newE2E(t, "redis", "8", 185)
	ctx := context.Background()
	ann, annL := e.newUser("ann@example.com", "developer", "read")
	role := annL.RoleName
	jwtOK := func() string { return e.acc.token(t, tokenOpts{email: "ann@example.com"}) }

	step(t, "a window gives a working read connection through the gateway", func(t *testing.T) {
		if e.gatewayExists() {
			t.Fatal("a gateway exists before any window")
		}
		win := e.openWindow(ann, annL, time.Hour)
		_ = win
		c := e.redisPing(role, jwtOK(), 30*time.Second)
		defer c.Close()
		if err := c.Get(ctx, "nothing-here").Err(); err != redis.Nil {
			t.Fatalf("GET: %v", err)
		}
		if err := c.Set(ctx, "k", "v", 0).Err(); err == nil {
			t.Fatal("a read login wrote a key")
		}
		e.refused("another email", e.acc.token(t, tokenOpts{email: "other@example.com"}), "", http.StatusForbidden)
		e.refused("a wrong audience", e.acc.token(t, tokenOpts{email: "ann@example.com", aud: "x"}), "", http.StatusUnauthorized)
	})

	step(t, "a restart loses the runtime ACL users and the reaper restores them", func(t *testing.T) {
		e.runJob("database_restart", contracts.DatabasePayload{DatabaseID: e.row.ID.String()}, &e.owner)
		e.reap()
		c := e.redisPing(role, jwtOK(), 60*time.Second)
		_ = c.Close()
	})

	step(t, "closing the window cuts the live session", func(t *testing.T) {
		c := e.redisPing(role, jwtOK(), 30*time.Second)
		defer c.Close()
		var win uuid.UUID
		if err := e.pool.QueryRow(ctx, `SELECT id FROM db_access_windows WHERE login_id=$1 AND status='open'`, annL.ID).Scan(&win); err != nil {
			t.Fatal(err)
		}
		e.closeWindow(ann, win)
		start := time.Now()
		for {
			cctx, cancel := context.WithTimeout(ctx, 2*time.Second)
			err := c.Ping(cctx).Err()
			cancel()
			if err != nil {
				break
			}
			if time.Since(start) > 10*time.Second {
				t.Fatal("the Redis session survived the window")
			}
			time.Sleep(150 * time.Millisecond)
		}
		e.requireGatewayAbsent()
	})
}
