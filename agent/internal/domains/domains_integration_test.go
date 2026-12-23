//go:build integration

package domains

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/ashis05/modulo/agent/internal/cloudflare"
	"github.com/ashis05/modulo/agent/internal/config"
	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/agent/internal/queue"
	"github.com/ashis05/modulo/agent/internal/routes"
	"github.com/ashis05/modulo/agent/internal/testdb"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

type env struct {
	t      *testing.T
	pool   *pgxpool.Pool
	svc    *Service
	cf     *cloudflare.Fake
	router *routes.FakeDomainRouter
	proj   uuid.UUID
	app    uuid.UUID
	now    time.Time
	nocf   bool
}

func newEnv(t *testing.T) *env {
	t.Helper()
	pool, _ := testdb.New(t)
	e := &env{t: t, pool: pool, cf: &cloudflare.Fake{}, router: &routes.FakeDomainRouter{}, now: time.Now()}
	e.proj = testdb.Project(t, pool, "proj")
	testdb.Installation(t, pool, 1, 10, "acme/site")
	e.app = testdb.App(t, pool, e.proj, "web", 10, "main")
	e.svc = &Service{
		Q: db.New(pool), Router: e.router, ZoneID: strings.Repeat("a", 32), BaseDomain: "platform.test",
		Now: func() time.Time { return e.now },
		API: func() (cloudflare.API, error) {
			if e.nocf {
				return nil, config.ErrCloudflareNotConfigured
			}
			return e.cf, nil
		},
	}
	return e
}

func (e *env) domain(app uuid.UUID, host, status string) db.Domain {
	e.t.Helper()
	var id uuid.UUID
	err := e.pool.QueryRow(context.Background(),
		`INSERT INTO domains (app_id, project_id, hostname, mode, status, deadline_at)
		 SELECT $1, project_id, $2, 'saas', $3, now() + interval '7 days' FROM apps WHERE id = $1 RETURNING id`,
		app, host, status).Scan(&id)
	if err != nil {
		e.t.Fatal(err)
	}
	return e.get(id)
}

func (e *env) get(id uuid.UUID) db.Domain {
	e.t.Helper()
	d, err := e.svc.Q.GetDomain(context.Background(), id)
	if err != nil {
		e.t.Fatal(err)
	}
	return d
}

func (e *env) exists(id uuid.UUID) bool {
	_, err := e.svc.Q.GetDomain(context.Background(), id)
	return err == nil
}

func job(d db.Domain) db.Job {
	p, _ := json.Marshal(map[string]string{"domain_id": d.ID.String()})
	return db.Job{Payload: p, Attempts: 1, MaxAttempts: 5}
}

func (e *env) jobs(typ string) int {
	return testdb.Count(e.t, e.pool, "SELECT 1 FROM jobs WHERE type = '"+typ+"' AND status = 'queued'")
}

func (e *env) audits(action string) int {
	return testdb.Count(e.t, e.pool, "SELECT 1 FROM audit_log WHERE action = '"+action+"'")
}

func (e *env) mustOK(err error) {
	e.t.Helper()
	if err != nil {
		e.t.Fatal(err)
	}
}

func TestPollDelay(t *testing.T) {
	for _, c := range []struct {
		age  time.Duration
		want time.Duration
	}{
		{0, time.Minute}, {9 * time.Minute, time.Minute},
		{10 * time.Minute, 5 * time.Minute}, {23 * time.Hour, 5 * time.Minute},
		{24 * time.Hour, 30 * time.Minute}, {6 * 24 * time.Hour, 30 * time.Minute},
	} {
		if got := PollDelay(c.age); got != c.want {
			t.Errorf("PollDelay(%v) = %v, want %v", c.age, got, c.want)
		}
	}
}

func TestAddCreatesOnceAndQueuesAPoll(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	d := e.domain(e.app, "www.example.com", "pending")
	e.mustOK(e.svc.Add(ctx, job(d)))

	got := e.get(d.ID)
	if !got.CfHostnameID.Valid || got.Status != "pending" || !got.SslStatus.Valid {
		t.Fatalf("row: %+v", got)
	}
	var recs []cloudflare.DNSRecord
	if err := json.Unmarshal(got.Records, &recs); err != nil || len(recs) == 0 {
		t.Fatalf("records: %s %v", got.Records, err)
	}
	if e.jobs("domain_verify") != 1 || e.audits("domain.added") != 1 {
		t.Fatalf("verify jobs %d, audits %d", e.jobs("domain_verify"), e.audits("domain.added"))
	}
	if n := testdb.Count(t, e.pool, "SELECT 1 FROM jobs WHERE type = 'domain_verify' AND requested_by IS NULL AND run_after > now() + interval '30 seconds'"); n != 1 {
		t.Fatalf("the poll must have no requester and a delay, got %d", n)
	}

	// A retry creates nothing and queues no second poll.
	e.mustOK(e.svc.Add(ctx, job(d)))
	if n := len(e.cf.CallsTo("CreateCustomHostname")); n != 1 {
		t.Fatalf("%d creates", n)
	}
	if e.jobs("domain_verify") != 1 {
		t.Fatalf("poll piled up: %d", e.jobs("domain_verify"))
	}
}

func TestAddAdoptsAHostnameCreatedBeforeACrash(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	// Cloudflare has it, the row does not know the id (crash between create and save).
	h, err := e.cf.CreateCustomHostname(ctx, e.svc.ZoneID, cloudflare.CreateHostnameInput{Hostname: "www.example.com"})
	e.mustOK(err)
	d := e.domain(e.app, "www.example.com", "pending")
	e.mustOK(e.svc.Add(ctx, job(d)))
	if n := len(e.cf.CallsTo("CreateCustomHostname")); n != 1 {
		t.Fatalf("created a second hostname: %d creates", n)
	}
	if e.get(d.ID).CfHostnameID.String != h.ID {
		t.Fatal("did not adopt the existing hostname")
	}
}

func TestAddRefusesAHostnameAnotherRowHolds(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	a := e.domain(e.app, "a.example.com", "pending")
	e.mustOK(e.svc.Add(ctx, job(a)))
	// Same Cloudflare object, wrongly claimed by a second row (simulated by renaming the fake's record).
	b := e.domain(e.app, "b.example.com", "pending")
	e.cf.Hostnames[e.get(a.ID).CfHostnameID.String].Hostname = "b.example.com"
	err := e.svc.Add(ctx, job(b))
	if !queue.IsPermanent(err) || e.get(b.ID).Status != "failed" {
		t.Fatalf("err %v, status %s", err, e.get(b.ID).Status)
	}
	if e.get(b.ID).CfHostnameID.Valid {
		t.Fatal("adopted someone else's hostname")
	}
}

func TestAddStopsAtTheCap(t *testing.T) {
	e := newEnv(t)
	e.svc.Limit = 1
	ctx := context.Background()
	_, _ = e.cf.CreateCustomHostname(ctx, e.svc.ZoneID, cloudflare.CreateHostnameInput{Hostname: "other.example.org"})
	d := e.domain(e.app, "www.example.com", "pending")
	e.mustOK(e.svc.Add(ctx, job(d)))
	got := e.get(d.ID)
	if got.Status != "failed" || !strings.Contains(got.Error.String, "Limit reached") {
		t.Fatalf("row: %s %q", got.Status, got.Error.String)
	}
	if len(e.cf.CallsTo("CreateCustomHostname")) != 1 || len(e.cf.CallsTo("DeleteCustomHostname")) != 0 {
		t.Fatalf("calls: %v", e.cf.Calls)
	}
}

func TestAddWithoutACloudflareToken(t *testing.T) {
	e := newEnv(t)
	e.nocf = true
	d := e.domain(e.app, "www.example.com", "pending")
	err := e.svc.Add(context.Background(), job(d))
	if !queue.IsPermanent(err) {
		t.Fatalf("want a permanent error, got %v", err)
	}
	got := e.get(d.ID)
	if got.Status != "failed" || got.Error.String != NotConfiguredMessage {
		t.Fatalf("row: %s %q", got.Status, got.Error.String)
	}
	if len(e.router.Calls) != 0 {
		t.Fatalf("routes were touched: %v", e.router.Calls)
	}
}

func TestAddRecordsWhyCloudflareSaidNo(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.cf.Fail = map[string]error{"CreateCustomHostname": cloudflare.ErrUnauthorized}
	d := e.domain(e.app, "www.example.com", "pending")
	if err := e.svc.Add(ctx, job(d)); !queue.IsPermanent(err) {
		t.Fatalf("err %v", err)
	}
	if got := e.get(d.ID); got.Status != "failed" || !strings.Contains(got.Error.String, "token") {
		t.Fatalf("row: %s %q", got.Status, got.Error.String)
	}

	// Another error is retried, and recorded on the last attempt.
	e.cf.Fail = map[string]error{"CreateCustomHostname": errors.New("422 hostname not allowed")}
	d2 := e.domain(e.app, "b.example.com", "pending")
	if err := e.svc.Add(ctx, job(d2)); err == nil || e.get(d2.ID).Status != "pending" {
		t.Fatalf("first attempt: %v %s", err, e.get(d2.ID).Status)
	}
	last := job(d2)
	last.Attempts, last.MaxAttempts = 5, 5
	if err := e.svc.Add(ctx, last); err == nil {
		t.Fatal("want the error")
	}
	if got := e.get(d2.ID); got.Status != "failed" || !strings.Contains(got.Error.String, "not allowed") {
		t.Fatalf("row: %s %q", got.Status, got.Error.String)
	}
}

func TestAddRefusesADeletingApp(t *testing.T) {
	e := newEnv(t)
	d := e.domain(e.app, "www.example.com", "pending")
	if _, err := e.pool.Exec(context.Background(), `UPDATE apps SET status = 'deleting' WHERE id = $1`, e.app); err != nil {
		t.Fatal(err)
	}
	_ = e.svc.Add(context.Background(), job(d))
	if e.get(d.ID).Status != "failed" || len(e.cf.CallsTo("CreateCustomHostname")) != 0 {
		t.Fatal("a deleting app must not get a hostname")
	}
}

func addAndGo(e *env, host string) db.Domain {
	d := e.domain(e.app, host, "pending")
	e.mustOK(e.svc.Add(context.Background(), job(d)))
	return e.get(d.ID)
}

func TestVerifyActivatesAndWritesTheRoute(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	d := addAndGo(e, "www.example.com")

	// Still pending: another poll is queued (the add already queued one; dedup keeps it at one).
	e.mustOK(e.svc.Verify(ctx, job(d)))
	if e.get(d.ID).Status != "pending" || e.jobs("domain_verify") != 1 || len(e.router.Files) != 0 {
		t.Fatalf("status %s, polls %d, files %v", e.get(d.ID).Status, e.jobs("domain_verify"), e.router.Files)
	}

	e.cf.SetStatus(d.CfHostnameID.String, cloudflare.HostnameActive, cloudflare.SSLActive)
	e.mustOK(e.svc.Verify(ctx, job(d)))
	got := e.get(d.ID)
	if got.Status != "active" || got.ActivatedAt == nil {
		t.Fatalf("row: %+v", got)
	}
	if hs := e.router.Files["web"]; len(hs) != 1 || hs[0].Name != "www.example.com" {
		t.Fatalf("route: %v", e.router.Files)
	}
	if e.audits("domain.active") != 1 {
		t.Fatal("no audit row")
	}
	// A repeat changes nothing and queues nothing.
	before := e.jobs("domain_verify")
	e.mustOK(e.svc.Verify(ctx, job(d)))
	if e.jobs("domain_verify") != before || len(e.router.Files["web"]) != 1 {
		t.Fatal("repeat was not idempotent")
	}
}

func TestVerifyFailureState(t *testing.T) {
	e := newEnv(t)
	d := addAndGo(e, "www.example.com")
	e.cf.SetStatus(d.CfHostnameID.String, "blocked", "pending_validation", "blocked by Cloudflare policy")
	e.mustOK(e.svc.Verify(context.Background(), job(d)))
	got := e.get(d.ID)
	if got.Status != "failed" || !strings.Contains(got.Error.String, "blocked by Cloudflare policy") {
		t.Fatalf("row: %s %q", got.Status, got.Error.String)
	}
	if len(e.router.Files) != 0 {
		t.Fatal("a failed domain must not be routed")
	}
}

func TestVerifyDelaySchedule(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	for _, c := range []struct {
		age  time.Duration
		want time.Duration
	}{{2 * time.Minute, time.Minute}, {time.Hour, 5 * time.Minute}, {30 * time.Hour, 30 * time.Minute}} {
		if _, err := e.pool.Exec(ctx, `DELETE FROM jobs`); err != nil {
			t.Fatal(err)
		}
		d := addAndGo(e, strings.ReplaceAll(c.age.String(), ".", "-")+".example.com")
		if _, err := e.pool.Exec(ctx, `DELETE FROM jobs`); err != nil {
			t.Fatal(err)
		}
		e.now = d.CreatedAt.Add(c.age)
		e.mustOK(e.svc.Verify(ctx, job(d)))
		var secs float64
		if err := e.pool.QueryRow(ctx, `SELECT extract(epoch FROM run_after - now()) FROM jobs WHERE type = 'domain_verify'`).Scan(&secs); err != nil {
			t.Fatal(err)
		}
		if secs < c.want.Seconds()-5 || secs > c.want.Seconds()+5 {
			t.Errorf("age %v: next poll in %.0fs, want about %v", c.age, secs, c.want)
		}
	}
}

func TestVerifyGivesUpAfterSevenDays(t *testing.T) {
	e := newEnv(t)
	d := addAndGo(e, "www.example.com")
	e.now = d.DeadlineAt.Add(time.Minute)
	e.mustOK(e.svc.Verify(context.Background(), job(d)))
	got := e.get(d.ID)
	if got.Status != "failed" || !strings.Contains(got.Error.String, "7 days") {
		t.Fatalf("row: %s %q", got.Status, got.Error.String)
	}
	if len(e.cf.Hostnames) != 0 {
		t.Fatal("the hostname must be deleted at Cloudflare")
	}
	if !e.exists(d.ID) {
		t.Fatal("the row stays so the admin sees why")
	}
}

func TestVerifyOutageRetriesAndKeepsTheChainAlive(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	d := addAndGo(e, "www.example.com")
	e.cf.Fail = map[string]error{"GetCustomHostname": errors.New("503 unavailable")}
	if err := e.svc.Verify(ctx, job(d)); err == nil {
		t.Fatal("want a normal job error so the queue backs off")
	}
	if e.get(d.ID).Status != "pending" {
		t.Fatal("an outage must not fail the domain")
	}
	// On the last attempt a delayed poll is queued, so the chain survives.
	if _, err := e.pool.Exec(ctx, `DELETE FROM jobs`); err != nil {
		t.Fatal(err)
	}
	last := job(d)
	last.Attempts = last.MaxAttempts
	if err := e.svc.Verify(ctx, last); err == nil {
		t.Fatal("want the error")
	}
	if e.jobs("domain_verify") != 1 {
		t.Fatal("no follow-up poll")
	}
}

func TestVerifyEndsWhenTheDomainIsGone(t *testing.T) {
	e := newEnv(t)
	d := addAndGo(e, "www.example.com")
	if _, err := e.pool.Exec(context.Background(), `DELETE FROM domains WHERE id = $1`, d.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := e.pool.Exec(context.Background(), `DELETE FROM jobs`); err != nil {
		t.Fatal(err)
	}
	e.mustOK(e.svc.Verify(context.Background(), job(d)))
	if e.jobs("domain_verify") != 0 {
		t.Fatal("the chain must stop")
	}
	// A removing domain also stops the chain.
	d2 := addAndGo(e, "b.example.com")
	_, _ = e.pool.Exec(context.Background(), `UPDATE domains SET status = 'removing' WHERE id = $1`, d2.ID)
	_, _ = e.pool.Exec(context.Background(), `DELETE FROM jobs`)
	e.mustOK(e.svc.Verify(context.Background(), job(d2)))
	if e.jobs("domain_verify") != 0 || e.get(d2.ID).Status != "removing" {
		t.Fatal("verify must leave a removing domain alone")
	}
}

func activate(e *env, host string) db.Domain {
	d := addAndGo(e, host)
	e.cf.SetStatus(d.CfHostnameID.String, cloudflare.HostnameActive, cloudflare.SSLActive)
	e.mustOK(e.svc.Verify(context.Background(), job(d)))
	return e.get(d.ID)
}

func TestRemoveDropsTheRouteBeforeCloudflareAndFreesTheName(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	d := activate(e, "www.example.com")
	e.router.Calls = nil
	e.cf.Calls = nil
	e.mustOK(e.svc.Remove(ctx, job(d)))
	if e.exists(d.ID) || len(e.router.Files) != 0 || len(e.cf.Hostnames) != 0 {
		t.Fatal("not fully removed")
	}
	if e.audits("domain.removed") != 1 {
		t.Fatal("no audit row")
	}
	if len(e.router.Calls) == 0 || len(e.cf.CallsTo("DeleteCustomHostname")) != 1 {
		t.Fatalf("calls: %v %v", e.router.Calls, e.cf.Calls)
	}
	// The name is free for another app.
	testdb.Installation(t, e.pool, 2, 20, "acme/other")
	other := testdb.App(t, e.pool, e.proj, "other", 20, "main")
	e.domain(other, "www.example.com", "pending")
}

func TestRemoveCloudflareFailureKeepsTheRowAndReconcileRetries(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	d := activate(e, "www.example.com")
	e.cf.Fail = map[string]error{"DeleteCustomHostname": errors.New("503")}
	if err := e.svc.Remove(ctx, job(d)); err == nil {
		t.Fatal("want an error so the job retries")
	}
	got := e.get(d.ID)
	if got.Status != "removing" {
		t.Fatalf("status %s", got.Status)
	}
	if len(e.router.Files) != 0 {
		t.Fatal("the route must already be gone")
	}
	// The job was lost: reconcile queues it again, once.
	e.mustOK(e.svc.Reconcile(ctx))
	e.mustOK(e.svc.Reconcile(ctx))
	if e.jobs("domain_remove") != 1 {
		t.Fatalf("remove jobs: %d", e.jobs("domain_remove"))
	}
	e.cf.Fail = nil
	e.mustOK(e.svc.Remove(ctx, job(d)))
	if e.exists(d.ID) {
		t.Fatal("row still there")
	}
}

func TestRemoveWithoutATokenKeepsAHostnameThatExists(t *testing.T) {
	e := newEnv(t)
	d := activate(e, "www.example.com")
	e.nocf = true
	if err := e.svc.Remove(context.Background(), job(d)); err == nil || !strings.Contains(err.Error(), "not configured") {
		t.Fatalf("err %v", err)
	}
	if !e.exists(d.ID) || len(e.cf.Hostnames) != 1 {
		t.Fatal("must keep the row while the hostname exists at Cloudflare")
	}
	// A domain that never reached Cloudflare can go without a token.
	d2 := e.domain(e.app, "never.example.com", "failed")
	e.mustOK(e.svc.Remove(context.Background(), job(d2)))
	if e.exists(d2.ID) {
		t.Fatal("a domain with no hostname id needs no Cloudflare")
	}
}

func TestRemoveAllForApp(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	a := activate(e, "a.example.com")
	b := addAndGo(e, "b.example.com")

	// Cloudflare is down: the error comes back, rows stay, the route is already gone.
	e.cf.Fail = map[string]error{"DeleteCustomHostname": errors.New("503")}
	if err := e.svc.RemoveAllForApp(ctx, e.app, "web", uuid.NullUUID{}); err == nil {
		t.Fatal("want the error so delete_app retries")
	}
	if len(e.router.Files) != 0 || !e.exists(a.ID) || !e.exists(b.ID) {
		t.Fatal("route must be gone and rows kept")
	}

	e.cf.Fail = nil
	e.mustOK(e.svc.RemoveAllForApp(ctx, e.app, "web", uuid.NullUUID{}))
	if e.exists(a.ID) || e.exists(b.ID) || len(e.cf.Hostnames) != 0 {
		t.Fatal("domains and hostnames must be gone")
	}
	// Running it again is fine.
	e.mustOK(e.svc.RemoveAllForApp(ctx, e.app, "web", uuid.NullUUID{}))
}

func TestRemoveAllForAppWithoutATokenFailsClearly(t *testing.T) {
	e := newEnv(t)
	a := activate(e, "a.example.com")
	e.nocf = true
	err := e.svc.RemoveAllForApp(context.Background(), e.app, "web", uuid.NullUUID{})
	if err == nil || !strings.Contains(err.Error(), "not configured") || !e.exists(a.ID) {
		t.Fatalf("err %v", err)
	}
}

func TestReconcileRepairsRoutesAndLostJobs(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	d := activate(e, "www.example.com")

	// A deleted file comes back.
	e.router.Files = nil
	e.mustOK(e.svc.Reconcile(ctx))
	if hs := e.router.Files["web"]; len(hs) != 1 || hs[0].Name != "www.example.com" {
		t.Fatalf("not repaired: %v", e.router.Files)
	}
	// A stale file goes.
	e.router.Files["ghost"] = []routes.Host{{Name: "x.example.com"}}
	e.mustOK(e.svc.Reconcile(ctx))
	if _, ok := e.router.Files["ghost"]; ok {
		t.Fatal("stale file kept")
	}
	// A failed domain is not routed.
	if _, err := e.pool.Exec(ctx, `UPDATE domains SET status = 'failed' WHERE id = $1`, d.ID); err != nil {
		t.Fatal(err)
	}
	e.mustOK(e.svc.Reconcile(ctx))
	if len(e.router.Files) != 0 {
		t.Fatal("a failed domain must not be routed")
	}

	// A pending domain with a lost poll gets one, once.
	p := addAndGo(e, "p.example.com")
	if _, err := e.pool.Exec(ctx, `DELETE FROM jobs`); err != nil {
		t.Fatal(err)
	}
	e.mustOK(e.svc.Reconcile(ctx))
	e.mustOK(e.svc.Reconcile(ctx))
	if e.jobs("domain_verify") != 1 {
		t.Fatalf("polls: %d", e.jobs("domain_verify"))
	}
	// One that never got its hostname gets its add job back.
	q := e.domain(e.app, "q.example.com", "pending")
	e.mustOK(e.svc.Reconcile(ctx))
	if e.jobs("domain_add") != 1 {
		t.Fatalf("adds: %d", e.jobs("domain_add"))
	}
	_ = p
	_ = q
}

func TestReconcileReportsOrphansWithoutDeleting(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	_, _ = e.cf.CreateCustomHostname(ctx, e.svc.ZoneID, cloudflare.CreateHostnameInput{Hostname: "orphan.example.org"})
	e.mustOK(e.svc.Reconcile(ctx))
	if len(e.cf.Hostnames) != 1 || len(e.cf.CallsTo("DeleteCustomHostname")) != 0 {
		t.Fatal("reconcile must only report")
	}
}

func TestReconcileWithoutATokenKeepsRoutes(t *testing.T) {
	e := newEnv(t)
	activate(e, "www.example.com")
	e.nocf = true
	e.router.Files = nil
	e.mustOK(e.svc.Reconcile(context.Background()))
	if len(e.router.Files["web"]) != 1 {
		t.Fatal("routes of active domains must keep working without a token")
	}
}

func (e *env) exec(q string, args ...any) {
	e.t.Helper()
	if _, err := e.pool.Exec(context.Background(), q, args...); err != nil {
		e.t.Fatal(err)
	}
}

// The redirect follows from the database on every sync and reconcile: on with a
// verified primary, off when the switch is off, the primary is cleared, or the
// primary is no longer verified. An unverified domain can never be the target.
func TestSyncRedirectsTheDefaultAddressToTheVerifiedPrimary(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	a := activate(e, "www.example.com")
	b := activate(e, "other.example.org")
	appID := e.app

	// No primary: no redirect.
	e.mustOK(e.svc.Sync(ctx, appID))
	if got := e.router.Redirects["web"]; got != "" {
		t.Fatalf("redirect without a primary: %q", got)
	}

	// Primary set (default switch is on): redirect to it; the other domain just serves.
	e.exec(`UPDATE domains SET is_primary = true WHERE id = $1`, a.ID)
	e.mustOK(e.svc.Sync(ctx, appID))
	if got := e.router.Redirects["web"]; got != "www.example.com" {
		t.Fatalf("redirect: %q", got)
	}
	if len(e.router.Files["web"]) != 2 {
		t.Fatalf("both custom domains must keep serving: %v", e.router.Files["web"])
	}

	// Reconcile writes the same thing.
	e.router.Redirects = nil
	e.mustOK(e.svc.Reconcile(ctx))
	if got := e.router.Redirects["web"]; got != "www.example.com" {
		t.Fatalf("reconcile redirect: %q", got)
	}

	// Switch off: dropped on the next sync and on reconcile.
	e.exec(`UPDATE apps SET redirect_to_primary = false WHERE id = $1`, appID)
	e.mustOK(e.svc.Sync(ctx, appID))
	if got := e.router.Redirects["web"]; got != "" {
		t.Fatalf("redirect with the switch off: %q", got)
	}
	e.mustOK(e.svc.Reconcile(ctx))
	if got := e.router.Redirects["web"]; got != "" {
		t.Fatalf("reconcile kept the redirect: %q", got)
	}
	e.exec(`UPDATE apps SET redirect_to_primary = true WHERE id = $1`, appID)

	// The primary stops being verified: the database clears the flag and the redirect goes.
	e.exec(`UPDATE domains SET status = 'failed' WHERE id = $1`, a.ID)
	if e.get(a.ID).IsPrimary {
		t.Fatal("a failed domain kept its primary flag")
	}
	e.mustOK(e.svc.Sync(ctx, appID))
	if got := e.router.Redirects["web"]; got != "" {
		t.Fatalf("redirect to an unverified domain: %q", got)
	}

	// A pending domain cannot be made primary at all.
	p := e.domain(appID, "p.example.com", "pending")
	if _, err := e.pool.Exec(ctx, `UPDATE domains SET is_primary = true WHERE id = $1`, p.ID); err == nil {
		t.Fatal("a pending domain became primary")
	}

	// Removing the primary domain drops the redirect.
	e.exec(`UPDATE domains SET is_primary = true WHERE id = $1`, b.ID)
	e.mustOK(e.svc.Sync(ctx, appID))
	if got := e.router.Redirects["web"]; got != "other.example.org" {
		t.Fatalf("redirect: %q", got)
	}
	e.mustOK(e.svc.Remove(ctx, job(b)))
	if got := e.router.Redirects["web"]; got != "" {
		t.Fatalf("redirect kept after removal: %q", got)
	}
}
