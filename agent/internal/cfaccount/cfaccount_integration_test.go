//go:build integration

package cfaccount

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"github.com/ashis05/modulo/agent/internal/cloudflare"
	"github.com/ashis05/modulo/agent/internal/config"
	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/agent/internal/dockerx"
	"github.com/ashis05/modulo/agent/internal/domains"
	"github.com/ashis05/modulo/agent/internal/queue"
	"github.com/ashis05/modulo/agent/internal/routes"
	"github.com/ashis05/modulo/agent/internal/runtimenames"
	"github.com/ashis05/modulo/agent/internal/secrets"
	"github.com/ashis05/modulo/agent/internal/testdb"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	userToken = "USER-CF-TOKEN-do-not-leak-0123456789"
	cfAcctHex = "0123456789abcdef0123456789abcdef"
	image     = "cloudflare/cloudflared@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
)

type env struct {
	t       *testing.T
	pool    *pgxpool.Pool
	q       *db.Queries
	cs      *Service
	dom     *domains.Service
	cf      *cloudflare.Fake
	dk      *dockerx.Fake
	router  *routes.FakeDomainRouter
	logs    *bytes.Buffer
	proj    uuid.UUID
	app     uuid.UUID
	acct    uuid.UUID
	openErr error
}

func newEnv(t *testing.T) *env {
	t.Helper()
	pool, _ := testdb.New(t)
	e := &env{t: t, pool: pool, q: db.New(pool), cf: &cloudflare.Fake{}, dk: &dockerx.Fake{}, router: &routes.FakeDomainRouter{}, logs: &bytes.Buffer{}}
	e.cf.ZoneList = []cloudflare.Zone{{ID: "zone-ex", Name: "example.com"}, {ID: "zone-sc", Name: "platform.test"}}
	log := slog.New(slog.NewTextHandler(e.logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	e.proj = testdb.Project(t, pool, "proj")
	testdb.Installation(t, pool, 1, 10, "acme/site")
	e.app = testdb.App(t, pool, e.proj, "web", 10, "main")
	e.dom = &domains.Service{Q: e.q, Router: e.router, BaseDomain: "platform.test", Log: log,
		API: func() (cloudflare.API, error) { return nil, config.ErrCloudflareNotConfigured }}
	e.cs = &Service{
		Q: e.q, Docker: e.dk, Domains: e.dom, Routes: e.dom, ConnectorImage: image, BaseDomain: "platform.test", Log: log,
		Client: func(config.Secret) (cloudflare.API, error) { return e.cf, nil },
		Open: func([]byte, string) (config.Secret, error) {
			if e.openErr != nil {
				return config.Secret{}, e.openErr
			}
			return config.NewSecret(userToken), nil
		},
	}
	e.dom.Account = e.cs
	e.acct = e.account("connecting")
	return e
}

func (e *env) account(status string) uuid.UUID {
	e.t.Helper()
	var id uuid.UUID
	err := e.pool.QueryRow(context.Background(),
		`INSERT INTO cf_accounts (project_id, name, account_id, sealed_api_token, key_id, status)
		 VALUES ($1, 'main', $2, '\x01', 'k', $3) RETURNING id`, e.proj, cfAcctHex, status).Scan(&id)
	if err != nil {
		e.t.Fatal(err)
	}
	return id
}

func payload(id uuid.UUID) []byte {
	b, _ := json.Marshal(map[string]string{"cf_account_id": id.String(), "domain_id": id.String()})
	return b
}

func job(id uuid.UUID) db.Job { return db.Job{Payload: payload(id), Attempts: 1, MaxAttempts: 5} }

// adminJob is a job with a real platform admin as its requester, which the
// platform-admin jobs need (and the audit entry's actor must exist).
func (e *env) adminJob(t *testing.T) db.Job {
	t.Helper()
	j := job(e.acct)
	j.RequestedBy = uuid.NullUUID{UUID: testdb.User(t, e.pool, true), Valid: true}
	return j
}

func (e *env) connect() error { return e.cs.Connect(context.Background(), job(e.acct)) }

func (e *env) connected() {
	e.t.Helper()
	if err := e.connect(); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) getAcct() db.GetCfAccountRow {
	e.t.Helper()
	a, err := e.q.GetCfAccount(context.Background(), e.acct)
	if err != nil {
		e.t.Fatal(err)
	}
	return a
}

func (e *env) domain(host, status string) db.Domain {
	e.t.Helper()
	var id uuid.UUID
	err := e.pool.QueryRow(context.Background(),
		`INSERT INTO domains (app_id, project_id, hostname, mode, cf_account_id, status, deadline_at)
		 VALUES ($1, $2, $3, 'account', $4, $5, now() + interval '7 days') RETURNING id`,
		e.app, e.proj, host, e.acct, status).Scan(&id)
	if err != nil {
		e.t.Fatal(err)
	}
	return e.get(id)
}

func (e *env) get(id uuid.UUID) db.Domain {
	e.t.Helper()
	d, err := e.q.GetDomain(context.Background(), id)
	if err != nil {
		e.t.Fatal(err)
	}
	return d
}

func (e *env) exists(id uuid.UUID) bool {
	_, err := e.q.GetDomain(context.Background(), id)
	return err == nil
}

func (e *env) add(d db.Domain) error {
	return e.dom.Add(context.Background(), job(d.ID))
}

func (e *env) noLeak(what string, errs ...error) {
	e.t.Helper()
	all := e.logs.String()
	for _, err := range errs {
		if err != nil {
			all += err.Error()
		}
	}
	for _, secret := range []string{userToken, "fake-tunnel-token"} {
		if strings.Contains(all, secret) {
			e.t.Fatalf("%s: a token appeared in logs or errors:\n%s", what, all)
		}
	}
}

func (e *env) ingress() []string {
	e.t.Helper()
	var out []string
	for _, tun := range e.cf.Tunnels {
		for _, r := range e.cf.Configs[tun.ID].Ingress {
			out = append(out, r.Hostname+" -> "+r.Service)
		}
	}
	return out
}

func TestConnectCreatesTunnelConnectorAndHidesTokens(t *testing.T) {
	e := newEnv(t)
	e.connected()
	a := e.getAcct()
	if a.Status != "connected" || !a.TunnelID.Valid || a.ConnectorContainer.String != ConnectorName(e.acct) {
		t.Fatalf("account: %+v", a)
	}
	// Only usable zones are stored; the platform's own zone is never offered.
	var zs []cloudflare.Zone
	_ = json.Unmarshal(a.Zones, &zs)
	if len(zs) != 1 || zs[0].Name != "example.com" {
		t.Fatalf("zones = %v", zs)
	}
	if got := e.ingress(); len(got) != 1 || got[0] != " -> http_status:404" {
		t.Fatalf("initial ingress = %v", got)
	}
	spec := e.dk.Containers[ConnectorName(e.acct)].Spec
	if p := dockerx.ConnectorHardeningProblems(spec); len(p) != 0 {
		t.Fatalf("connector not hardened: %v", p)
	}
	if spec.Network != "modulo_connect" || spec.Labels[contractsLabel] != e.acct.String() {
		t.Fatalf("spec network/labels: %+v", spec)
	}
	for _, s := range append(append([]string{spec.Image, spec.Name}, spec.Cmd...), flat(spec.Labels)...) {
		if strings.Contains(s, "fake-tunnel-token") || strings.Contains(s, userToken) {
			t.Fatalf("a token is on the command line, image or labels: %q", s)
		}
	}
	if len(spec.Env) != 1 || !strings.HasPrefix(spec.Env[0], "TUNNEL_TOKEN=fake-tunnel-token") {
		t.Fatal("the tunnel token must be passed only as TUNNEL_TOKEN")
	}
	if testdb.Count(t, e.pool, "SELECT 1 FROM audit_log WHERE action = 'cf.connected'") != 1 {
		t.Fatal("no cf.connected audit row")
	}
	e.noLeak("connect")

	// A retry creates nothing new.
	e.connected()
	if n := len(e.cf.CallsTo("CreateTunnel")); n != 1 {
		t.Fatalf("%d tunnels created", n)
	}
}

const contractsLabel = "modulo.cf_account"

func flat(m map[string]string) []string {
	var out []string
	for k, v := range m {
		out = append(out, k, v)
	}
	return out
}

func TestConnectNamesTheMissingPermission(t *testing.T) {
	cases := []struct {
		method string
		want   string
	}{
		{"VerifyToken", "rejected this token"},
		{"ListZones", "Zone / Zone / Read"},
		{"ListDNSRecords", "Zone / DNS / Edit"},
		{"FindTunnelByName", "Cloudflare Tunnel / Edit"},
	}
	for _, c := range cases {
		t.Run(c.method, func(t *testing.T) {
			e := newEnv(t)
			e.cf.Fail = map[string]error{c.method: cloudflare.ErrUnauthorized}
			err := e.connect()
			if !queue.IsPermanent(err) {
				t.Fatalf("err = %v, want permanent", err)
			}
			a := e.getAcct()
			if a.Status != "error" || !strings.Contains(a.Error.String, c.want) {
				t.Fatalf("status %q error %q, want it to mention %q", a.Status, a.Error.String, c.want)
			}
			if len(e.dk.Containers) != 0 {
				t.Fatal("a connector was started for a failed connect")
			}
			e.noLeak(c.method, err)
		})
	}
}

func TestConnectNeedsAZoneAndTheImage(t *testing.T) {
	e := newEnv(t)
	e.cf.ZoneList = []cloudflare.Zone{{ID: "z", Name: "platform.test"}} // only the platform's own
	_ = e.connect()
	if a := e.getAcct(); a.Status != "error" || !strings.Contains(a.Error.String, "no zone") {
		t.Fatalf("account: %q %q", a.Status, a.Error.String)
	}

	e = newEnv(t)
	e.cs.ConnectorImage = ""
	_ = e.connect()
	if a := e.getAcct(); a.Status != "error" || !strings.Contains(a.Error.String, "connector image") {
		t.Fatalf("account: %q %q", a.Status, a.Error.String)
	}
}

func TestConnectUnopenableTokenAndTransientFailures(t *testing.T) {
	e := newEnv(t)
	e.openErr = secrets.ErrWrongKey
	err := e.connect()
	if !queue.IsPermanent(err) || e.getAcct().Status != "error" {
		t.Fatalf("err %v, status %s", err, e.getAcct().Status)
	}

	// A network failure retries; on the last attempt the account shows it.
	e = newEnv(t)
	e.cf.Fail = map[string]error{"ListZones": errors.New("cloudflare: GET /zones: request failed: timeout")}
	err = e.connect()
	if err == nil || queue.IsPermanent(err) || e.getAcct().Status != "connecting" {
		t.Fatalf("first attempt: %v, %s", err, e.getAcct().Status)
	}
	last := job(e.acct)
	last.Attempts, last.MaxAttempts = 5, 5
	_ = e.cs.Connect(context.Background(), last)
	if a := e.getAcct(); a.Status != "error" || !strings.Contains(a.Error.String, "list zones") {
		t.Fatalf("last attempt: %q %q", a.Status, a.Error.String)
	}
	e.noLeak("transient")
}

func TestConnectWaitsForTheTunnel(t *testing.T) {
	e := newEnv(t)
	e.cs.WaitTimeout = 1
	e.cs.WaitInterval = 1
	// The fake numbers tunnels tun-0001..; mark every future one as not connected.
	e.cf.NotConnected = map[string]bool{"tun-0001": true}
	err := e.connect()
	if err == nil || queue.IsPermanent(err) || e.getAcct().Status != "connecting" {
		t.Fatalf("err %v status %s", err, e.getAcct().Status)
	}
	last := job(e.acct)
	last.Attempts, last.MaxAttempts = 5, 5
	_ = e.cs.Connect(context.Background(), last)
	if a := e.getAcct(); a.Status != "error" || !strings.Contains(a.Error.String, "never reported a connection") {
		t.Fatalf("account: %q %q", a.Status, a.Error.String)
	}
}

func TestAddWildcardApexAndSubdomain(t *testing.T) {
	e := newEnv(t)
	e.connected()
	tun := e.getAcct().TunnelID.String
	for _, h := range []string{"*.example.com", "example.com", "www.example.com"} {
		d := e.domain(h, "pending")
		if err := e.add(d); err != nil {
			t.Fatalf("%s: %v", h, err)
		}
		got := e.get(d.ID)
		if got.Status != "active" || got.CfZoneID.String != "zone-ex" || got.CfDnsRecordID.String == "" {
			t.Fatalf("%s: %+v", h, got)
		}
		rec := e.cf.Records["zone-ex"][got.CfDnsRecordID.String]
		if rec.Name != h || rec.Content != tun+".cfargotunnel.com" || !rec.Proxied || rec.Comment != "modulo:"+d.ID.String() {
			t.Fatalf("%s: record %+v", h, rec)
		}
	}
	// Exact names before the wildcard, the 404 last, everything to Traefik.
	want := []string{"example.com -> http://traefik:80", "www.example.com -> http://traefik:80", "*.example.com -> http://traefik:80", " -> http_status:404"}
	if got := e.ingress(); strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("ingress = %v", got)
	}
	// The route file lists all three for the app.
	if len(e.router.Files["web"]) != 3 {
		t.Fatalf("route file: %v", e.router.Files["web"])
	}
	// A retry changes nothing.
	d := e.domain("shop.example.com", "pending")
	_ = e.add(d)
	_ = e.add(d)
	if n := len(e.cf.CallsTo("CreateDNSRecord")); n != 4 {
		t.Fatalf("%d records created", n)
	}
	e.noLeak("add")
}

func TestAddRefusesWithoutAZone(t *testing.T) {
	e := newEnv(t)
	e.connected()
	d := e.domain("www.unknown.org", "pending")
	err := e.add(d)
	if !queue.IsPermanent(err) {
		t.Fatalf("err = %v", err)
	}
	got := e.get(d.ID)
	if got.Status != "failed" || !strings.Contains(got.Error.String, "not inside any zone") {
		t.Fatalf("%q %q", got.Status, got.Error.String)
	}
	if len(e.cf.CallsTo("CreateDNSRecord")) != 0 || len(e.cf.CallsTo("PutTunnelConfig")) != 1 {
		t.Fatalf("calls: %v", e.cf.Calls)
	}
}

func TestZoneResolutionNeverReachesThePlatformDomain(t *testing.T) {
	e := newEnv(t)
	api := cloudflare.API(e.cf)
	for _, h := range []string{"app.platform.test", "*.platform.test", "platform.test"} {
		if _, err := e.cs.resolveZone(context.Background(), api, h); err == nil {
			t.Errorf("%s resolved", h)
		}
	}
	// The database refuses them too.
	_, err := e.pool.Exec(context.Background(),
		`INSERT INTO domains (app_id, project_id, hostname, mode, cf_account_id, deadline_at)
		 VALUES ($1, $2, 'x.platform.test', 'account', $3, now())`, e.app, e.proj, e.acct)
	if err == nil {
		t.Fatal("the CHECK let a platform name in")
	}
	// A zone the fake returns that does not contain the name is refused.
	e.cf.ZoneList = []cloudflare.Zone{{ID: "z", Name: "other.org"}}
	if _, err := e.cs.resolveZone(context.Background(), &lyingZones{e.cf}, "a.example.com"); !errors.Is(err, errBadZone) {
		t.Fatalf("err = %v", err)
	}
}

// lyingZones answers FindZone with a zone that does not hold the name.
type lyingZones struct{ *cloudflare.Fake }

func (l *lyingZones) FindZone(context.Context, string) (cloudflare.Zone, error) {
	return cloudflare.Zone{ID: "z", Name: "other.org"}, nil
}

func TestAddNeverTouchesARecordItDidNotCreate(t *testing.T) {
	e := newEnv(t)
	e.connected()
	e.cf.Records = map[string]map[string]cloudflare.DNSRecordInput{"zone-ex": {
		"theirs": {Name: "*.example.com", Content: "203.0.113.9", Type: "A", Comment: "mine"},
	}}
	d := e.domain("*.example.com", "pending")
	err := e.add(d)
	if !queue.IsPermanent(err) {
		t.Fatalf("err = %v", err)
	}
	got := e.get(d.ID)
	if got.Status != "failed" || !strings.Contains(got.Error.String, "DNS record already exists") {
		t.Fatalf("%q %q", got.Status, got.Error.String)
	}
	if r, ok := e.cf.Records["zone-ex"]["theirs"]; !ok || r.Content != "203.0.113.9" || len(e.cf.Records["zone-ex"]) != 1 {
		t.Fatalf("their record was changed: %v", e.cf.Records)
	}
	if len(e.cf.CallsTo("CreateDNSRecord")) != 0 || len(e.cf.CallsTo("DeleteDNSRecord")) != 0 {
		t.Fatalf("calls: %v", e.cf.Calls)
	}
	// A TXT record (SPF, verification) at the same name does not block a CNAME.
	e.cf.Records["zone-ex"]["txt"] = cloudflare.DNSRecordInput{Name: "www.example.com", Content: "v=spf1", Type: "TXT"}
	d2 := e.domain("www.example.com", "pending")
	if err := e.add(d2); err != nil || e.get(d2.ID).Status != "active" {
		t.Fatalf("err %v, status %s", err, e.get(d2.ID).Status)
	}
	// Removing the failed domain deletes nothing of theirs.
	e.mustRemove(d)
	if _, ok := e.cf.Records["zone-ex"]["theirs"]; !ok {
		t.Fatal("removing a failed domain deleted their record")
	}
}

func (e *env) mustRemove(d db.Domain) {
	e.t.Helper()
	if err := e.dom.Remove(context.Background(), job(d.ID)); err != nil {
		e.t.Fatal(err)
	}
}

func TestIngressIsRebuiltFromTheDatabase(t *testing.T) {
	e := newEnv(t)
	e.connected()
	tun := e.getAcct().TunnelID.String
	// Someone adds a rule at Cloudflare by hand.
	cfg := e.cf.Configs[tun]
	cfg.Ingress = append([]cloudflare.IngressRule{{Hostname: "evil.example.com", Service: "http://traefik:8082"}}, cfg.Ingress...)
	e.cf.Configs[tun] = cfg

	e.mustAdd("www.example.com")
	for _, line := range e.ingress() {
		if strings.Contains(line, "evil") || strings.Contains(line, "8082") {
			t.Fatalf("a hand-made rule survived: %v", e.ingress())
		}
	}
}

func (e *env) mustAdd(host string) db.Domain {
	e.t.Helper()
	d := e.domain(host, "pending")
	if err := e.add(d); err != nil {
		e.t.Fatal(err)
	}
	return e.get(d.ID)
}

func TestAddWaitsForAConnection(t *testing.T) {
	e := newEnv(t)
	e.connected()
	e.cf.NotConnected = map[string]bool{e.getAcct().TunnelID.String: true}
	d := e.domain("www.example.com", "pending")
	err := e.add(d)
	if err == nil || queue.IsPermanent(err) || e.get(d.ID).Status != "pending" {
		t.Fatalf("err %v, status %s", err, e.get(d.ID).Status)
	}
	last := job(d.ID)
	last.Attempts, last.MaxAttempts = 5, 5
	_ = e.dom.Add(context.Background(), last)
	if got := e.get(d.ID); got.Status != "failed" {
		t.Fatalf("status %s", got.Status)
	}
}

func TestAddNeedsAConnectedAccount(t *testing.T) {
	e := newEnv(t) // still 'connecting'
	d := e.domain("www.example.com", "pending")
	if err := e.add(d); !queue.IsPermanent(err) || e.get(d.ID).Status != "failed" {
		t.Fatalf("err %v, status %s", err, e.get(d.ID).Status)
	}
}

func TestRemoveDeletesOnlyItsRecordAndRule(t *testing.T) {
	e := newEnv(t)
	e.connected()
	a := e.mustAdd("a.example.com")
	b := e.mustAdd("b.example.com")
	e.mustRemove(a)
	if e.exists(a.ID) {
		t.Fatal("row not deleted")
	}
	if _, ok := e.cf.Records["zone-ex"][a.CfDnsRecordID.String]; ok {
		t.Fatal("record not deleted")
	}
	if _, ok := e.cf.Records["zone-ex"][b.CfDnsRecordID.String]; !ok {
		t.Fatal("the other record was deleted")
	}
	if got := e.ingress(); len(got) != 2 || got[0] != "b.example.com -> http://traefik:80" {
		t.Fatalf("ingress = %v", got)
	}
	if len(e.router.Files["web"]) != 1 {
		t.Fatalf("route: %v", e.router.Files["web"])
	}
	// A second run (retry) is fine.
	if err := e.cs.Remove(context.Background(), a); err != nil {
		t.Fatal(err)
	}
}

func TestRemoveFindsARecordWhoseIdWasNeverSaved(t *testing.T) {
	e := newEnv(t)
	e.connected()
	d := e.domain("www.example.com", "removing")
	e.cf.Records = map[string]map[string]cloudflare.DNSRecordInput{"zone-ex": {
		"ours":   {Name: "www.example.com", Content: "x.cfargotunnel.com", Comment: "modulo:" + d.ID.String()},
		"theirs": {Name: "www.example.com", Content: "1.2.3.4", Type: "A", Comment: "keep"},
	}}
	e.mustRemove(d)
	if _, ok := e.cf.Records["zone-ex"]["ours"]; ok {
		t.Fatal("our record was left")
	}
	if _, ok := e.cf.Records["zone-ex"]["theirs"]; !ok {
		t.Fatal("their record was deleted")
	}
}

func TestDisconnectCleansEverythingAndRetries(t *testing.T) {
	e := newEnv(t)
	e.connected()
	tun := e.getAcct().TunnelID.String
	d1 := e.mustAdd("*.example.com")
	d2 := e.mustAdd("example.com")

	e.cf.FailOnce = map[string]error{"DeleteTunnel": errors.New("cloudflare: DELETE /accounts/{id}/cfd_tunnel/{id}: HTTP 500")}
	if err := e.cs.Disconnect(context.Background(), job(e.acct)); err == nil {
		t.Fatal("the failing step should fail the job")
	}
	if e.getAcct().Status != "disconnecting" {
		t.Fatalf("status = %s", e.getAcct().Status)
	}
	if e.exists(d1.ID) || e.exists(d2.ID) {
		t.Fatal("domains should already be gone")
	}
	// Retry finishes.
	if err := e.cs.Disconnect(context.Background(), job(e.acct)); err != nil {
		t.Fatal(err)
	}
	if testdb.Count(t, e.pool, "SELECT 1 FROM cf_accounts") != 0 {
		t.Fatal("account row remains")
	}
	if len(e.cf.Records["zone-ex"]) != 0 || len(e.cf.Tunnels) != 0 {
		t.Fatalf("Cloudflare leftovers: %v %v", e.cf.Records, e.cf.Tunnels)
	}
	if _, ok := e.cf.Configs[tun]; ok {
		t.Fatal("tunnel config remains")
	}
	if len(e.dk.Containers) != 0 {
		t.Fatal("connector remains")
	}
	if len(e.router.Files["web"]) != 0 {
		t.Fatalf("route file remains: %v", e.router.Files)
	}
	if testdb.Count(t, e.pool, "SELECT 1 FROM audit_log WHERE action = 'cf.disconnected'") != 1 {
		t.Fatal("no cf.disconnected audit row")
	}
	// And once more: gone is success.
	if err := e.cs.Disconnect(context.Background(), job(e.acct)); err != nil {
		t.Fatal(err)
	}
	e.noLeak("disconnect")
}

func TestDisconnectWithARevokedToken(t *testing.T) {
	e := newEnv(t)
	e.connected()
	d := e.mustAdd("www.example.com")
	e.cf.Fail = map[string]error{"DeleteDNSRecord": cloudflare.ErrUnauthorized, "DeleteTunnel": cloudflare.ErrUnauthorized}
	if err := e.cs.Disconnect(context.Background(), job(e.acct)); err != nil {
		t.Fatal(err)
	}
	if e.exists(d.ID) || testdb.Count(t, e.pool, "SELECT 1 FROM cf_accounts") != 0 || len(e.dk.Containers) != 0 {
		t.Fatal("Modulo side not cleaned")
	}
	if testdb.Count(t, e.pool, `SELECT 1 FROM audit_log WHERE action = 'cf.disconnected' AND metadata ->> 'left_behind' = 'true'`) != 1 {
		t.Fatal("the audit entry does not say what was left behind")
	}

	// A token that cannot even be opened is the same.
	e = newEnv(t)
	e.connected()
	e.mustAdd("www.example.com")
	e.openErr = secrets.ErrWrongKey
	if err := e.cs.Disconnect(context.Background(), job(e.acct)); err != nil {
		t.Fatal(err)
	}
	if testdb.Count(t, e.pool, "SELECT 1 FROM cf_accounts") != 0 || testdb.Count(t, e.pool, "SELECT 1 FROM domains") != 0 {
		t.Fatal("Modulo side not cleaned")
	}
}

func TestReconcileRepairsJobsAndConnectors(t *testing.T) {
	e := newEnv(t)
	e.connected()
	ctx := context.Background()

	// A stray connector, a stopped real one, a lost add job, a lost remove job, a lost connect job.
	stray := dockerx.ConnectorSpec{Name: "modulo-cf-deadbeef", Image: image, TunnelToken: config.NewSecret("x"), CfAccountID: uuid.NewString()}
	if err := e.dk.RunConnector(ctx, stray); err != nil {
		t.Fatal(err)
	}
	if err := e.dk.RemoveConnector(ctx, ConnectorName(e.acct)); err != nil {
		t.Fatal(err)
	}
	pend := e.domain("a.example.com", "pending")
	rem := e.domain("b.example.com", "removing")
	other := e.account2("connecting")
	_ = other

	if err := e.cs.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	if _, ok := e.dk.Containers["modulo-cf-deadbeef"]; ok {
		t.Fatal("stray connector kept")
	}
	if up, _ := e.dk.ConnectorRunning(ctx, ConnectorName(e.acct)); !up {
		t.Fatal("missing connector not restarted")
	}
	if testdb.Count(t, e.pool, "SELECT 1 FROM jobs WHERE type = 'domain_add' AND payload ->> 'domain_id' = $1", pend.ID.String()) != 1 ||
		testdb.Count(t, e.pool, "SELECT 1 FROM jobs WHERE type = 'domain_remove' AND payload ->> 'domain_id' = $1", rem.ID.String()) != 1 ||
		testdb.Count(t, e.pool, "SELECT 1 FROM jobs WHERE type = 'cf_connect'") != 1 {
		t.Fatal("lost jobs not re-queued")
	}
	// Running it again queues nothing new.
	if err := e.cs.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	if testdb.Count(t, e.pool, "SELECT 1 FROM jobs WHERE type IN ('domain_add','domain_remove','cf_connect')") != 3 {
		t.Fatal("reconcile piled up jobs")
	}
	e.noLeak("reconcile")
}

// When CONNECTOR_PREFIX changes, a connected account's running connector is
// replaced by one under the configured name (that one first, then the previous one
// goes), and a second pass changes nothing.
func TestReconcileReplacesTheConnectorAfterAPrefixChange(t *testing.T) {
	e := newEnv(t)
	n := otherNames(t)
	e.connected()
	ctx := context.Background()
	prevName := ConnectorName(e.acct) // alt-cf-<8>
	if _, ok := e.dk.Containers[prevName]; !ok {
		if err := e.dk.RunConnector(ctx, connectorSpec(e.acct, image, config.NewSecret("x"))); err != nil {
			t.Fatal(err)
		}
	}
	n.ConnectorPrefix = "modulo-cf-"
	runtimenames.Set(n)
	nextName := ConnectorName(e.acct)
	if nextName == prevName || !strings.HasPrefix(nextName, "modulo-cf-") {
		t.Fatalf("next name %q", nextName)
	}
	if err := e.cs.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	if _, ok := e.dk.Containers[prevName]; ok {
		t.Fatal("the previous connector was kept")
	}
	if up, _ := e.dk.ConnectorRunning(ctx, nextName); !up {
		t.Fatal("the next connector is not running")
	}
	calls := len(e.dk.Calls)
	if err := e.cs.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	for _, c := range e.dk.Calls[calls:] {
		if strings.HasPrefix(c, "RunConnector") || strings.HasPrefix(c, "RemoveConnector") {
			t.Fatalf("a second pass changed something: %s", c)
		}
	}
}

// account2 inserts a second account (a different Cloudflare account id) in the same project.
func (e *env) account2(status string) uuid.UUID {
	e.t.Helper()
	var id uuid.UUID
	err := e.pool.QueryRow(context.Background(),
		`INSERT INTO cf_accounts (project_id, name, account_id, sealed_api_token, key_id, status)
		 VALUES ($1, 'second', 'fedcba9876543210fedcba9876543210', '\x01', 'k', $2) RETURNING id`, e.proj, status).Scan(&id)
	if err != nil {
		e.t.Fatal(err)
	}
	return id
}

func TestADomainCannotUseAnotherProjectsAccount(t *testing.T) {
	e := newEnv(t)
	other := testdb.Project(t, e.pool, "other")
	testdb.Installation(t, e.pool, 2, 11, "acme/blog")
	otherApp := testdb.App(t, e.pool, other, "blog", 11, "main")
	_, err := e.pool.Exec(context.Background(),
		`INSERT INTO domains (app_id, project_id, hostname, mode, cf_account_id, deadline_at)
		 VALUES ($1, $2, 'x.example.com', 'account', $3, now())`, otherApp, other, e.acct)
	if err == nil {
		t.Fatal("a domain used another project's Cloudflare account")
	}
}

// cf_tunnel_rename: the tunnel of a connected account gets the configured name.
func TestRenameTunnel(t *testing.T) {
	e := newEnv(t)
	n := otherNames(t)
	e.connected()
	ctx := context.Background()
	prevName := e.getAcct().TunnelName.String
	if prevName != "alt-proj" {
		t.Fatalf("tunnel %q", prevName)
	}
	tunnelID := e.getAcct().TunnelID.String

	// With the current settings the wanted name is the one it has: nothing happens.
	e.cf.Calls = nil
	if err := e.cs.RenameTunnel(ctx, e.adminJob(t)); err != nil {
		t.Fatal(err)
	}
	for _, c := range e.cf.Calls {
		if strings.HasPrefix(c, "RenameTunnel") {
			t.Fatalf("renamed with the default settings: %v", e.cf.Calls)
		}
	}

	n.TunnelPrefix = "modulo-"
	runtimenames.Set(n)
	if err := e.cs.RenameTunnel(ctx, e.adminJob(t)); err != nil {
		t.Fatal(err)
	}
	a := e.getAcct()
	if a.TunnelName.String != "modulo-proj" || a.TunnelID.String != tunnelID {
		t.Fatalf("account tunnel %q %q", a.TunnelID.String, a.TunnelName.String)
	}
	if e.cf.Tunnels[tunnelID].Name != "modulo-proj" {
		t.Fatalf("at Cloudflare: %q", e.cf.Tunnels[tunnelID].Name)
	}
	// The connector and the ingress were not touched.
	for _, c := range e.dk.Calls {
		if strings.HasPrefix(c, "RemoveConnector") {
			t.Fatalf("the connector was touched: %s", c)
		}
	}
	// Again: nothing to do.
	e.cf.Calls = nil
	if err := e.cs.RenameTunnel(ctx, e.adminJob(t)); err != nil {
		t.Fatal(err)
	}
	for _, c := range e.cf.Calls {
		if strings.HasPrefix(c, "RenameTunnel") {
			t.Fatal("renamed twice")
		}
	}
}

func TestRenameTunnelLeavesWhatItCannotRenamePending(t *testing.T) {
	for name, tc := range map[string]struct {
		fail   error
		open   error
		reason string
	}{
		"token lacks the permission": {fail: cloudflare.ErrUnauthorized, reason: "token_lacks_permission"},
		"tunnel is gone":             {fail: cloudflare.ErrNotFound, reason: "tunnel_not_found"},
		"name taken":                 {fail: cloudflare.ErrConflict, reason: "name_taken"},
		"token cannot be opened":     {open: secrets.ErrCannotOpen, reason: "token_unusable"},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			names := otherNames(t)
			e.connected()
			before := e.getAcct()
			names.TunnelPrefix = "modulo-"
			runtimenames.Set(names)
			e.cf.Fail = map[string]error{"RenameTunnel": tc.fail}
			e.openErr = tc.open
			if err := e.cs.RenameTunnel(context.Background(), e.adminJob(t)); err != nil {
				t.Fatalf("a tunnel that cannot be renamed is not a job error: %v", err)
			}
			if after := e.getAcct(); after.TunnelName != before.TunnelName {
				t.Fatalf("the stored name changed: %q", after.TunnelName.String)
			}
			var n int
			_ = e.pool.QueryRow(context.Background(),
				`SELECT count(*) FROM audit_log WHERE action = 'cf_tunnel.rename_pending' AND metadata->>'reason' = $1`, tc.reason).Scan(&n)
			if n != 1 {
				t.Fatalf("pending entry for %q: %d", tc.reason, n)
			}
			e.noLeak("rename", nil)
		})
	}
}

func TestRenameTunnelRetriesANetworkError(t *testing.T) {
	e := newEnv(t)
	n := otherNames(t)
	e.connected()
	n.TunnelPrefix = "modulo-"
	runtimenames.Set(n)
	e.cf.Fail = map[string]error{"RenameTunnel": errors.New("connection reset")}
	if err := e.cs.RenameTunnel(context.Background(), e.adminJob(t)); err == nil || queue.IsPermanent(err) {
		t.Fatalf("a network error must be retried: %v", err)
	}
}

// otherNames makes the connector and tunnel names of the test another family,
// so the tests start from names that differ from the defaults.
func otherNames(t *testing.T) runtimenames.Names {
	t.Helper()
	n := runtimenames.Defaults()
	n.ConnectorPrefix, n.TunnelPrefix = "alt-cf-", "alt-"
	runtimenames.Set(n)
	t.Cleanup(runtimenames.Reset)
	return n
}
