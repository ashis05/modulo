package dbaccess

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ashis05/modulo/agent/internal/config"
	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/agent/internal/dockerx"
	"github.com/ashis05/modulo/agent/internal/routes"
	"github.com/ashis05/modulo/contracts"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
)

const goodVerifier = "SCRAM-SHA-256$4096:AAAAAAAAAAAAAAAAAAAAAA==$" +
	"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="

func TestParseVerifier(t *testing.T) {
	if err := ParseVerifier(goodVerifier); err != nil {
		t.Fatal(err)
	}
	b32 := base64.StdEncoding.EncodeToString(make([]byte, 32))
	b16 := base64.StdEncoding.EncodeToString(make([]byte, 16))
	bad := []string{
		"", "md5abcdef", "plainpassword",
		"SCRAM-SHA-256$4095:" + b16 + "$" + b32 + ":" + b32,                                                // too few iterations
		"SCRAM-SHA-256$200001:" + b16 + "$" + b32 + ":" + b32,                                              // too many
		"SCRAM-SHA-256$4096:" + base64.StdEncoding.EncodeToString(make([]byte, 8)) + "$" + b32 + ":" + b32, // salt size
		"SCRAM-SHA-256$4096:" + b16 + "$" + b16 + ":" + b32,                                                // StoredKey size
		"SCRAM-SHA-256$4096:" + b16 + "$" + b32 + ":" + b16,                                                // ServerKey size
		goodVerifier + "'; DROP ROLE app; --",
		goodVerifier + "\n",
	}
	for _, v := range bad {
		if ParseVerifier(v) == nil {
			t.Errorf("accepted %q", v)
		}
	}
}

func TestRoleNameIsStrict(t *testing.T) {
	for _, ok := range []string{"ix_0123456789ab"} {
		if !ValidRole(ok) {
			t.Errorf("rejected %q", ok)
		}
	}
	for _, bad := range []string{"app", "modulo_ro", "modulo_rw", "modulo_admin", "default", "ix_", "ix_0123456789a", "ix_0123456789abc",
		"ix_0123456789AB", "IX_0123456789ab", "ix_0123456789ab ", "xix_0123456789ab", "ix_0123456789ab;DROP", "postgres"} {
		if ValidRole(bad) {
			t.Errorf("accepted %q", bad)
		}
	}
	// A listing that carries platform roles never yields them.
	roles, err := parsePostgresRoles("app|t||0\nmodulo_ro|t||0\nmodulo_admin|t||0\nix_0123456789ab|f||0\nix_zzzzzzzzzzzz|f||0\n")
	if err != nil || len(roles) != 1 || roles[0].Name != "ix_0123456789ab" {
		t.Fatalf("roles = %+v %v", roles, err)
	}
	acl := "user default on nopass ~* &* +@all\nuser app on #aa ~* +@all\nuser modulo_ro on #bb\nuser ix_0123456789ab off #cc ~*\nuser ix_NOTHEX123456 off\n"
	users := parseACLList(acl)
	if len(users) != 1 || users[0].Name != "ix_0123456789ab" || users[0].On {
		t.Fatalf("users = %+v", users)
	}
	// The SQL pattern is the same strict one.
	if !strings.Contains(postgresListScript(), `'^ix_[0-9a-f]{12}$'`) {
		t.Fatal("the role list query is not strict")
	}
}

func TestScriptsRefuseBadInput(t *testing.T) {
	if _, err := PostgresLoginScript("app", goodVerifier, false); err == nil {
		t.Error("login script for the app role")
	}
	if _, err := PostgresLoginScript("ix_0123456789ab", "md5deadbeef", false); err == nil {
		t.Error("login script with an md5 verifier")
	}
	if _, err := postgresDropScript("modulo_admin"); err == nil {
		t.Error("drop script for modulo_admin")
	}
	if _, err := redisSetUser("ix_0123456789ab", "nothex", false, false); err == nil {
		t.Error("redis user with a bad hash")
	}
	if _, err := redisSetUser("default", strings.Repeat("a", 64), false, false); err == nil {
		t.Error("redis script for the default user")
	}
	s, err := PostgresLoginScript("ix_0123456789ab", goodVerifier, true)
	if err != nil || !strings.Contains(s, "NOLOGIN") || !strings.Contains(s, "SET role = 'app'") || strings.Contains(s, "pg_read_all_data TO") {
		t.Fatalf("write script: %v\n%s", err, s)
	}
	r, _ := PostgresLoginScript("ix_0123456789ab", goodVerifier, false)
	if !strings.Contains(r, "pg_read_all_data TO") || !strings.Contains(r, "default_transaction_read_only = on") || strings.Contains(r, "GRANT app") {
		t.Fatalf("read script:\n%s", r)
	}
}

func TestRenderGrantsHasNoVerifier(t *testing.T) {
	exp := time.Date(2026, 12, 8, 10, 0, 0, 999, time.FixedZone("x", 3600))
	b, err := RenderGrants([]Grant{{WindowID: "w1", Email: "  Alice@Example.COM ", ExpiresAt: exp, Access: "write"}})
	if err != nil {
		t.Fatal(err)
	}
	want := `{"windows":[{"window_id":"w1","email":"alice@example.com","expires_at":"2026-12-08T09:00:00Z","access":"write"}]}`
	if string(b) != want {
		t.Fatalf("got %s", b)
	}
	if _, err := RenderGrants([]Grant{{Access: "admin"}}); err == nil {
		t.Fatal("bad access level accepted")
	}
	empty, _ := RenderGrants(nil)
	if string(empty) != `{"windows":[]}` {
		t.Fatalf("empty = %s", empty)
	}
	// Files are readable by uid 65534 and replaced atomically.
	dir := t.TempDir()
	f := Files{Dir: dir}
	if err := f.WriteGrants("dbg-0123456789", []Grant{{WindowID: "w", Email: "a@b.c", ExpiresAt: exp, Access: "read"}}); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{filepath.Join(dir, "dbg-0123456789"), filepath.Join(dir, "dbg-0123456789", "grants.json")} {
		fi, err := os.Stat(p)
		if err != nil || fi.Mode().Perm()&0o044 == 0 {
			t.Fatalf("%s not world readable: %v %v", p, fi, err)
		}
	}
	if f.WriteGrants("../escape", nil) == nil || f.WriteGrants("dbg-xyz", nil) == nil {
		t.Fatal("a bad label was accepted")
	}
}

// ---- certs

func rsaCerts(t *testing.T, bits int) []byte {
	t.Helper()
	k, err := rsa.GenerateKey(rand.Reader, bits)
	if err != nil {
		t.Fatal(err)
	}
	e := base64.RawURLEncoding.EncodeToString(big.NewInt(int64(k.E)).Bytes())
	n := base64.RawURLEncoding.EncodeToString(k.N.Bytes())
	return []byte(fmt.Sprintf(`{"keys":[{"kid":"k1","kty":"RSA","alg":"RS256","use":"sig","e":%q,"n":%q}],"public_cert":{"kid":"k1","cert":"x"}}`, e, n))
}

func tlsFetcher(t *testing.T, h http.HandlerFunc, master string) *CertFetcher {
	t.Helper()
	srv := httptest.NewTLSServer(h)
	t.Cleanup(srv.Close)
	u, _ := url.Parse(srv.URL)
	c := srv.Client()
	c.Timeout = 2 * time.Second
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &CertFetcher{Team: u.Host, Client: c, Master: master}
}

func TestCertsFetchValidatesBeforeReplacing(t *testing.T) {
	good := rsaCerts(t, 2048)
	master := filepath.Join(t.TempDir(), "certs.json")
	mode := "good"
	var gotPath string
	f := tlsFetcher(t, func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		switch mode {
		case "good":
			_, _ = w.Write(good)
		case "junk":
			_, _ = w.Write([]byte("<html>"))
		case "nokeys":
			_, _ = w.Write([]byte(`{"keys":[]}`))
		case "weak":
			_, _ = w.Write(rsaCerts(t, 1024))
		case "big":
			_, _ = w.Write([]byte(strings.Repeat("a", certsMaxBytes+10)))
		case "500":
			http.Error(w, "no", 500)
		case "redirect":
			http.Redirect(w, r, "https://evil.example/", http.StatusFound)
		case "slow":
			time.Sleep(3 * time.Second)
		}
	}, master)
	ctx := context.Background()
	if b, err := f.Refresh(ctx); err != nil || string(b) != string(good) || gotPath != "/cdn-cgi/access/certs" {
		t.Fatalf("good: %v path=%s", err, gotPath)
	}
	onDisk, _ := os.ReadFile(master)
	if string(onDisk) != string(good) {
		t.Fatal("master not written")
	}
	for _, m := range []string{"junk", "nokeys", "weak", "big", "500", "redirect", "slow"} {
		mode = m
		b, err := f.Refresh(ctx)
		if err == nil {
			t.Errorf("%s: no error", m)
		}
		if string(b) != string(good) {
			t.Errorf("%s: did not keep the last good body", m)
		}
		if disk, _ := os.ReadFile(master); string(disk) != string(good) {
			t.Errorf("%s: the master file was replaced", m)
		}
	}
	// A new instance (an agent restart) reads the last good file.
	f2 := &CertFetcher{Team: "x.example", Master: master}
	if string(f2.Current()) != string(good) {
		t.Fatal("restart lost the last good certs")
	}
}

func TestCertsOnlyHTTPSFromTheConfiguredTeam(t *testing.T) {
	c := &CertFetcher{Team: "team.cloudflareaccess.com"}
	u, err := c.url()
	if err != nil || u != "https://team.cloudflareaccess.com/cdn-cgi/access/certs" {
		t.Fatalf("url = %q %v", u, err)
	}
	for _, bad := range []string{"", "evil.example/x", "a@evil.example", "evil.example?x", "a b"} {
		if _, err := (&CertFetcher{Team: bad}).url(); err == nil {
			t.Errorf("team %q accepted", bad)
		}
	}
	// A plain-http server is never contacted: the request is https, so the
	// handshake fails and nothing is stored.
	hit := false
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hit = true }))
	defer srv.Close()
	pu, _ := url.Parse(srv.URL)
	f := &CertFetcher{Team: pu.Host, Client: &http.Client{Timeout: time.Second, Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}}}
	if _, err := f.Refresh(context.Background()); err == nil || hit {
		t.Fatalf("plain http reached: err=%v hit=%v", err, hit)
	}
	if f.Current() != nil {
		t.Fatal("something was stored")
	}
}

// ---- gateway spec and route

func testService(t *testing.T) (*Service, db.Database) {
	t.Helper()
	w, err := routes.NewGatewayWriter(t.TempDir(), "platform.test")
	if err != nil {
		t.Fatal(err)
	}
	id := uuid.New()
	row := db.Database{
		ID: id, ProjectID: uuid.New(), Slug: "main", Kind: "postgres", Version: "18", Status: "ready",
		ContainerName: pgtype.Text{String: "modulo-db-" + shortID(id), Valid: true},
		GatewayLabel:  "dbg-0123456789",
	}
	return &Service{
		Docker: &dockerx.Fake{}, Routes: w,
		Cfg: config.Config{
			DBGateImage: "ghcr.io/x/modulo-dbgate@sha256:" + strings.Repeat("a", 64), AccessTeamDomain: "team.cloudflareaccess.com",
			AccessAUD: strings.Repeat("b", 64), DBGateHostSuffix: "platform.test", TraefikContainer: "modulo-traefik",
		},
	}, row
}

func TestGatewaySpec(t *testing.T) {
	s, row := testService(t)
	spec, err := s.BuildGatewaySpec(row)
	if err != nil {
		t.Fatal(err)
	}
	if p := dockerx.GatewayHardeningProblems(spec); len(p) > 0 {
		t.Fatal(p)
	}
	if spec.Network != "proj_"+row.ProjectID.String() {
		t.Fatalf("network %q", spec.Network)
	}
	for _, l := range []string{contracts.LabelApp, contracts.LabelDeployment, contracts.LabelDatabase} {
		if _, has := spec.Labels[l]; has {
			t.Errorf("label %s present", l)
		}
	}
	if spec.Labels[contracts.LabelProject] != row.ProjectID.String() || spec.Labels[contracts.LabelKind] != "gateway" {
		t.Fatalf("labels %v", spec.Labels)
	}
	want := []string{"ACCESS_AUD=" + strings.Repeat("b", 64), "ACCESS_ISSUER=https://team.cloudflareaccess.com",
		"GATEWAY_HOST=dbg-0123456789.platform.test", "UPSTREAM=" + row.ContainerName.String + ":5432"}
	if fmt.Sprint(spec.Env) != fmt.Sprint(want) {
		t.Fatalf("env %v", spec.Env)
	}
	m := spec.Mounts[0]
	if m.Source != "modulo-dbgate-grants" || !m.ReadOnly || m.Subpath != "dbg-0123456789" || spec.User != "65534:65534" {
		t.Fatalf("mount/user %+v %s", m, spec.User)
	}
	row.Kind = "redis"
	r, _ := s.BuildGatewaySpec(row)
	if !strings.HasSuffix(r.Env[3], ":6379") {
		t.Fatalf("redis upstream %v", r.Env)
	}
	// The route host is exactly GATEWAY_HOST.
	body, err := s.Routes.Render(row.GatewayLabel, spec.Name)
	if err != nil || !strings.Contains(string(body), "Host(`dbg-0123456789.platform.test`)") || !strings.Contains(string(body), "http://"+spec.Name+":8080") {
		t.Fatalf("route: %v\n%s", err, body)
	}
	if _, err := s.Routes.Render("app-demo", spec.Name); err == nil {
		t.Fatal("route for a non-gateway label")
	}
	if _, err := s.Routes.Render(row.GatewayLabel, "modulo-demo-abc123"); err == nil {
		t.Fatal("route to an app container")
	}
}

func TestNotConfigured(t *testing.T) {
	s, _ := testService(t)
	s.Cfg.DBGateImage = ""
	s.Q = &db.Queries{}
	for name, h := range map[string]func(context.Context, db.Job) error{
		"open": s.HandleOpen, "close": s.HandleClose, "remove": s.HandleRemove, "login": s.HandleLogin, "reap": s.HandleReap,
	} {
		p, _ := json.Marshal(map[string]string{"window_id": uuid.NewString(), "login_id": uuid.NewString()})
		// A nil pool would panic if the handler touched the database before the gate.
		func() {
			defer func() {
				if recover() != nil && name != "login" && name != "open" {
					t.Errorf("%s touched the database before the config gate", name)
				}
			}()
			err := h(context.Background(), db.Job{Payload: p})
			if err == nil || !strings.Contains(err.Error(), "not configured") {
				t.Errorf("%s: err = %v", name, err)
			}
		}()
	}
}
