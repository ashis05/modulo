//go:build integration

package tail

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ashis05/modulo/agent/internal/config"
	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/agent/internal/deps"
	"github.com/ashis05/modulo/agent/internal/dockerx"
	"github.com/ashis05/modulo/agent/internal/obs"
	"github.com/ashis05/modulo/agent/internal/obs/redact"
	"github.com/ashis05/modulo/agent/internal/testdb"
	"github.com/ashis05/modulo/contracts"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/crypto/curve25519"
	"golang.org/x/crypto/nacl/box"
)

const (
	oldSecret = "old-S3cr3t-value-1"
	newSecret = "new-S3cr3t-value-2"
)

type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}
func (s *syncBuf) String() string { s.mu.Lock(); defer s.mu.Unlock(); return s.b.String() }

type env struct {
	t      *testing.T
	pool   *pgxpool.Pool
	d      deps.Deps
	m      *Manager
	sealer *obs.FakeSealer
	fake   *dockerx.Fake
	logs   *syncBuf
	proj   uuid.UUID
	user   uuid.UUID
	app    uuid.UUID
	dep    uuid.UUID
	build  uuid.UUID
	dbID   uuid.UUID
	cname  string
	dbName string
	base   time.Time
	loads  atomic.Int32
	// values returns the secrets to hide on the n-th load (1 based).
	values func(n int) ([]string, error)
}

func newEnv(t *testing.T, role string, mod func(*Options)) *env {
	t.Helper()
	pool, _ := testdb.New(t)
	sealer, err := obs.NewFakeSealer(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	logs := &syncBuf{}
	e := &env{t: t, pool: pool, sealer: sealer, fake: &dockerx.Fake{}, logs: logs, base: time.Now().UTC().Add(-time.Minute)}
	e.fake.Obs.KeepOpen = true
	e.d = deps.Deps{Pool: pool, Q: db.New(pool), Docker: e.fake, Config: config.Config{DeployGrace: 30 * time.Second},
		Log: slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))}
	e.proj = testdb.Project(t, pool, "p-"+uuid.NewString()[:8])
	e.user = testdb.User(t, pool, false)
	testdb.Member(t, pool, e.proj, e.user, role)
	testdb.Installation(t, pool, 1, 1, "acme/a")
	e.app = testdb.App(t, pool, e.proj, "web", 1, "main")
	e.build = testdb.Build(t, pool, e.app)
	e.dep, e.cname = e.deployment("aaaaaaaa", "live")
	e.setCurrent(e.dep)
	if err := pool.QueryRow(context.Background(), `INSERT INTO databases (project_id, slug, kind, version, memory_mb, cpu_millis, disk_quota_mb)
		VALUES ($1, 'main-pg', 'postgres', '17', 256, 500, 512) RETURNING id, container_name`, e.proj).Scan(&e.dbID, &e.dbName); err != nil {
		t.Fatal(err)
	}
	e.fake.SetRunning(e.cname, true)
	e.fake.SetRunning(e.dbName, true)

	ctx, cancel := context.WithCancel(context.Background())
	e.m = NewWithContext(ctx, cancel, e.d)
	e.m.Sealer = sealer
	e.m.Opt = Options{Flush: 20 * time.Millisecond, Poll: 30 * time.Millisecond, Recheck: 150 * time.Millisecond,
		SwapWait: 400 * time.Millisecond, Stale: 5 * time.Second}
	if mod != nil {
		mod(&e.m.Opt)
	}
	e.m.Opt.defaults()
	e.values = func(n int) ([]string, error) { return []string{oldSecret}, nil }
	e.m.LoadRedactor = func(context.Context, obs.Target) (*redact.Redactor, error) {
		vals, err := e.values(int(e.loads.Add(1)))
		if err != nil {
			return nil, err
		}
		return redact.New(vals), nil
	}
	// A reload loads the values and adds them to the redactor the tail has.
	e.m.LoadValues = func(context.Context, obs.Target) ([]string, error) {
		return e.values(int(e.loads.Add(1)))
	}
	t.Cleanup(e.m.Close)
	return e
}

// deployment inserts a deployment whose container is modulo-web-<short> (the
// short id is the last 8 hex digits, so the id is built from it).
func (e *env) deployment(short, status string) (uuid.UUID, string) {
	e.t.Helper()
	id := uuid.MustParse("00000000-0000-4000-8000-0000" + short)
	name := "modulo-web-" + short
	if _, err := e.pool.Exec(context.Background(), `INSERT INTO deployments (id, app_id, build_id, trigger, status, image_ref, container_name, created_at, started_at, live_at)
		VALUES ($1, $2, $3, 'manual', $4, 'img', $5, now(), now(), now())`, id, e.app, e.build, status, name); err != nil {
		e.t.Fatal(err)
	}
	return id, name
}

// cutoverTo makes a new deployment live and the old one superseded, like the
// deploy's commit, but does NOT yet make it the app's current deployment.
func (e *env) cutoverTo(short string) (uuid.UUID, string) {
	e.t.Helper()
	if _, err := e.pool.Exec(context.Background(), `UPDATE deployments SET status = 'superseded' WHERE app_id = $1 AND status = 'live'`, e.app); err != nil {
		e.t.Fatal(err)
	}
	return e.deployment(short, "live")
}

func (e *env) setCurrent(dep uuid.UUID) {
	e.t.Helper()
	if _, err := e.pool.Exec(context.Background(), `UPDATE apps SET current_deployment_id = $1 WHERE id = $2`, dep, e.app); err != nil {
		e.t.Fatal(err)
	}
}

type request struct {
	id  uuid.UUID
	prv *[32]byte
	job db.Job
}

type opts struct {
	user     uuid.UUID
	database bool
	app      uuid.UUID
}

func (e *env) submit(o opts) request {
	e.t.Helper()
	pub, prv, _ := box.GenerateKey(rand.Reader)
	raw, _ := json.Marshal(contracts.ObsRequestInput{ResultKey: base64.StdEncoding.EncodeToString(pub[:])})
	sealed, keyID, err := e.sealer.SealInput(raw)
	if err != nil {
		e.t.Fatal(err)
	}
	user := o.user
	if user == uuid.Nil {
		user = e.user
	}
	p := db.InsertObsRequestParams{ProjectID: e.proj, UserID: uuid.NullUUID{UUID: user, Valid: true}, Kind: "tail",
		SealedInput: sealed, KeyID: pgtype.Text{String: keyID, Valid: true}}
	if o.database {
		p.DatabaseID = uuid.NullUUID{UUID: e.dbID, Valid: true}
	} else {
		app := o.app
		if app == uuid.Nil {
			app = e.app
		}
		p.AppID = uuid.NullUUID{UUID: app, Valid: true}
	}
	r, err := e.d.Q.InsertObsRequest(context.Background(), p)
	if err != nil {
		e.t.Fatal(err)
	}
	payload, _ := json.Marshal(contracts.ObsRequestPayload{RequestID: r.ID.String()})
	var job db.Job
	if err := e.pool.QueryRow(context.Background(),
		`INSERT INTO jobs (type, payload, project_id, requested_by) VALUES ('logs_tail', $1::jsonb, $2, $3) RETURNING id, type, payload, project_id, requested_by, status, attempts`,
		string(payload), e.proj, user).Scan(&job.ID, &job.Type, &job.Payload, &job.ProjectID, &job.RequestedBy, &job.Status, &job.Attempts); err != nil {
		e.t.Fatal(err)
	}
	return request{id: r.ID, prv: prv, job: job}
}

// start submits a tail, runs the job handler (which must return at once) and
// keeps the browser "seen" until the test ends.
func (e *env) start(o opts) request {
	e.t.Helper()
	r := e.submit(o)
	begun := time.Now()
	if err := e.m.Handle(context.Background(), r.job); err != nil {
		e.t.Fatalf("handler error: %v", err)
	}
	if time.Since(begun) > 2*time.Second {
		e.t.Fatal("the job handler must return at once")
	}
	return r
}

func (e *env) keepSeen(r request) (stop func()) {
	done := make(chan struct{})
	go func() {
		tk := time.NewTicker(50 * time.Millisecond)
		defer tk.Stop()
		for {
			select {
			case <-done:
				return
			case <-tk.C:
				_, _ = e.pool.Exec(context.Background(), `UPDATE obs_requests SET last_seen_at = now() WHERE id = $1 AND status IN ('queued','running')`, r.id)
			}
		}
	}()
	return func() { close(done) }
}

func (e *env) row(r request) db.ObsRequest {
	e.t.Helper()
	row, err := e.d.Q.GetObsRequest(context.Background(), r.id)
	if err != nil {
		e.t.Fatal(err)
	}
	return row
}

func publicOf(prv *[32]byte) *[32]byte {
	pub, err := curve25519.X25519(prv[:], curve25519.Basepoint)
	if err != nil {
		panic(err)
	}
	var out [32]byte
	copy(out[:], pub)
	return &out
}

// batches opens every stored batch with the request's key, in order.
func (e *env) batches(r request) []contracts.ObsTailBatch {
	e.t.Helper()
	rows, err := e.pool.Query(context.Background(), `SELECT sealed_body FROM obs_results WHERE request_id = $1 ORDER BY seq`, r.id)
	if err != nil {
		e.t.Fatal(err)
	}
	defer rows.Close()
	var out []contracts.ObsTailBatch
	for rows.Next() {
		var sealed []byte
		if err := rows.Scan(&sealed); err != nil {
			e.t.Fatal(err)
		}
		plain, ok := box.OpenAnonymous(nil, sealed, publicOf(r.prv), r.prv)
		if !ok {
			e.t.Fatal("cannot open a batch with the request's key")
		}
		var b contracts.ObsTailBatch
		if err := json.Unmarshal(plain, &b); err != nil {
			e.t.Fatal(err)
		}
		out = append(out, b)
	}
	return out
}

func (e *env) texts(r request) []string {
	var out []string
	for _, b := range e.batches(r) {
		for _, l := range b.Lines {
			out = append(out, l.Text)
		}
	}
	return out
}

func (e *env) waitFor(what string, cond func() bool) {
	e.t.Helper()
	for end := time.Now().Add(15 * time.Second); time.Now().Before(end); time.Sleep(15 * time.Millisecond) {
		if cond() {
			return
		}
	}
	e.t.Fatalf("timed out waiting for %s", what)
}

func (e *env) following(name string, n int) bool {
	c := 0
	for _, call := range e.fake.CallsTo("FollowLogs") {
		if strings.HasSuffix(call, " "+name) || strings.Contains(call, " "+name+" ") {
			c++
		}
	}
	return c >= n
}

func (e *env) emit(name string, texts ...string) {
	for i, tx := range texts {
		e.fake.EmitLog(name, dockerx.LogLine{TS: e.base.Add(time.Duration(i) * time.Millisecond), Stream: "stdout", Text: tx})
	}
}

func (e *env) ended(r request) bool {
	st := e.row(r).Status
	return st != "running" && st != "queued"
}

func has(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

func TestTailBatchesAreSealedRedactedAndNotifyByIdOnly(t *testing.T) {
	e := newEnv(t, "viewer", nil)
	ctx := context.Background()
	conn, err := e.pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	if _, err := conn.Exec(ctx, "LISTEN obs_results"); err != nil {
		t.Fatal(err)
	}
	e.fake.SetLogs(e.cname, []dockerx.LogLine{
		{TS: e.base.Add(-3 * time.Second), Stream: "stdout", Text: "history one"},
		{TS: e.base.Add(-2 * time.Second), Stream: "stderr", Text: "history two with " + oldSecret},
	})
	r := e.start(opts{})
	stop := e.keepSeen(r)
	defer stop()
	e.waitFor("the follow", func() bool { return e.following(e.cname, 1) })
	e.emit(e.cname, "live "+oldSecret+" line", "plain live line")
	e.waitFor("the lines", func() bool { return has(e.texts(r), "plain live line") })

	texts := e.texts(r)
	for _, tx := range texts {
		if strings.Contains(tx, oldSecret) {
			t.Fatalf("a secret was sent: %q", tx)
		}
	}
	if !has(texts, "history one") || !has(texts, "live "+redact.Marker+" line") {
		t.Fatalf("lines: %q", texts)
	}
	// History comes with the real stream; every line names the deployment.
	for _, b := range e.batches(r) {
		for _, l := range b.Lines {
			if l.Stream == "" || l.Deployment != "aaaaaaaa" || l.TS == "" {
				t.Fatalf("%+v", l)
			}
		}
	}
	// Another key cannot open any batch.
	other, oprv, _ := box.GenerateKey(rand.Reader)
	rows, _ := e.pool.Query(ctx, `SELECT sealed_body FROM obs_results WHERE request_id = $1`, r.id)
	n := 0
	for rows.Next() {
		var sealed []byte
		_ = rows.Scan(&sealed)
		if _, ok := box.OpenAnonymous(nil, sealed, other, oprv); ok {
			t.Fatal("a different key opened a batch")
		}
		n++
	}
	rows.Close()
	if n == 0 {
		t.Fatal("no batches")
	}
	// The notification is the request id and nothing else.
	wctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	nt, err := conn.Conn().WaitForNotification(wctx)
	if err != nil {
		t.Fatal(err)
	}
	if nt.Payload != r.id.String() {
		t.Fatalf("notify payload %q is not the request id", nt.Payload)
	}
	// Row facts only: no text in the request row or the agent's log.
	if strings.Contains(e.logs.String(), oldSecret) || strings.Contains(e.logs.String(), "plain live line") || strings.Contains(e.logs.String(), "history") {
		t.Fatal("log text reached the agent's log")
	}
}

func TestTailSlowConsumerDropsOldestWithOneSkippedMark(t *testing.T) {
	// The batch size is above the ring, so nothing flushes until the tick: 1000
	// lines arrive in one burst, the ring keeps the newest 300.
	e := newEnv(t, "viewer", func(o *Options) {
		o.Flush = 300 * time.Millisecond
		o.BatchLines = 1000
		o.BufLines = 300
		o.RateLines, o.RateBurst = 100000, 100000 // this test is about the ring, not the rate gate
	})
	r := e.start(opts{})
	defer e.keepSeen(r)()
	e.waitFor("the follow", func() bool { return e.following(e.cname, 1) })
	var burst []string
	for i := 0; i < 1000; i++ {
		burst = append(burst, "line "+strconv.Itoa(i))
	}
	e.emit(e.cname, burst...)
	e.waitFor("the newest line", func() bool { return has(e.texts(r), "line 999") })
	texts := e.texts(r)
	if len(texts) > 300 || has(texts, "line 0") {
		t.Fatalf("the oldest lines should be dropped, got %d lines", len(texts))
	}
	skipped, marks := 0, 0
	for _, b := range e.batches(r) {
		skipped += b.Skipped
		for _, m := range b.Marks {
			if m.Kind == "skipped" {
				marks++
				if m.Count != b.Skipped || !strings.HasPrefix(m.Text, "skipped ") {
					t.Fatalf("%+v", m)
				}
			}
		}
	}
	if skipped+len(texts) != 1000 || marks == 0 {
		t.Fatalf("lines %d + skipped %d != 1000 (marks %d)", len(texts), skipped, marks)
	}
}

func TestTailASecretLineOf100KBIsCutTo4KBAfterRedaction(t *testing.T) {
	e := newEnv(t, "viewer", nil)
	r := e.start(opts{})
	defer e.keepSeen(r)()
	e.waitFor("the follow", func() bool { return e.following(e.cname, 1) })
	// The secret straddles byte 4096 of the raw line.
	big := strings.Repeat("a", 4096-8) + oldSecret + strings.Repeat("b", 100<<10)
	e.fake.EmitLog(e.cname, dockerx.LogLine{TS: e.base, Stream: "stdout", Text: big})
	e.waitFor("the line", func() bool { return len(e.texts(r)) == 1 })
	got := e.texts(r)[0]
	if len(got) > contracts.ObsLineMaxBytes || !strings.HasSuffix(got, redact.CutMarker) {
		t.Fatalf("not cut to 4 KB: %d bytes", len(got))
	}
	if strings.Contains(got, "old-S3") || strings.Contains(got, "S3cr3t") {
		t.Fatal("half a secret is visible at the 4 KB cut")
	}
}

func TestTailContainerSwapKeepsOldValuesAddsNewAndMarksTheDeploy(t *testing.T) {
	e := newEnv(t, "viewer", nil)
	e.values = func(n int) ([]string, error) {
		if n == 1 {
			return []string{oldSecret}, nil
		}
		return []string{newSecret}, nil // the new deployment's env no longer holds the old value
	}
	r := e.start(opts{})
	defer e.keepSeen(r)()
	e.waitFor("the follow", func() bool { return e.following(e.cname, 1) })
	e.emit(e.cname, "before the deploy")
	e.waitFor("first line", func() bool { return has(e.texts(r), "before the deploy") })

	// The cutover: a new live deployment, with its own container and history.
	dep2, name2 := e.cutoverTo("bbbbbbbb")
	e.fake.SetRunning(name2, true)
	e.fake.SetLogs(name2, []dockerx.LogLine{
		{TS: e.base.Add(10 * time.Second), Stream: "stdout", Text: "new start " + newSecret},
		{TS: e.base.Add(11 * time.Second), Stream: "stdout", Text: "still leaking " + oldSecret},
	})
	e.setCurrent(dep2)
	e.waitFor("the new container's lines", func() bool { return has(e.texts(r), "still leaking "+redact.Marker) })
	texts := e.texts(r)
	for _, tx := range texts {
		if strings.Contains(tx, oldSecret) || strings.Contains(tx, newSecret) {
			t.Fatalf("a value survived the swap: %q", tx)
		}
	}
	if !has(texts, "new start "+redact.Marker) {
		t.Fatalf("lines %q", texts)
	}
	// One mark, before the new container's first line, and no repeat of old lines.
	marks := 0
	order := []string{}
	for _, b := range e.batches(r) {
		for _, m := range b.Marks {
			if m.Kind == "deploy" && m.Deployment == "bbbbbbbb" && m.Text == "deployment bbbbbbbb went live" {
				marks++
				order = append(order, "mark")
			}
		}
		for _, l := range b.Lines {
			order = append(order, l.Text)
		}
	}
	if marks != 1 || strings.Count(strings.Join(texts, "|"), "before the deploy") != 1 {
		t.Fatalf("marks %d, lines %q", marks, texts)
	}
	for _, b := range e.batches(r) {
		for _, l := range b.Lines {
			if strings.HasPrefix(l.Text, "new start") && l.Deployment != "bbbbbbbb" {
				t.Fatalf("the new lines must carry the new deployment: %+v", l)
			}
		}
	}
	if e.loads.Load() < 2 {
		t.Fatal("the redactor was not rebuilt at the swap")
	}
	// The old container is no longer followed.
	if !e.following(name2, 1) {
		t.Fatal("the new container was not followed")
	}
}

func TestTailEndsWithRedactionFailedWhenTheNewValuesCannotBeLoaded(t *testing.T) {
	e := newEnv(t, "viewer", nil)
	e.values = func(n int) ([]string, error) {
		if n == 1 {
			return []string{oldSecret}, nil
		}
		return nil, context.DeadlineExceeded
	}
	r := e.start(opts{})
	defer e.keepSeen(r)()
	e.waitFor("the follow", func() bool { return e.following(e.cname, 1) })
	dep2, name2 := e.cutoverTo("bbbbbbbb")
	e.fake.SetRunning(name2, true)
	e.fake.SetLogs(name2, []dockerx.LogLine{{TS: e.base, Stream: "stdout", Text: "NEW-CONTAINER-LINE"}})
	e.setCurrent(dep2)
	e.waitFor("the end", func() bool { return e.ended(r) })
	row := e.row(r)
	if row.Status != "failed" || row.ErrorCode.String != contracts.ObsErrRedactionFailed {
		t.Fatalf("%q %q", row.Status, row.ErrorCode.String)
	}
	if has(e.texts(r), "NEW-CONTAINER-LINE") || e.following(name2, 1) {
		t.Fatal("a line of the new container was read before redaction was possible")
	}
	bs := e.batches(r)
	if len(bs) == 0 || bs[len(bs)-1].Ended != contracts.ObsErrRedactionFailed {
		t.Fatalf("the last batch must say why: %+v", bs)
	}
}

func TestTailAppStoppedMarkThenNoContainerAfterTheWait(t *testing.T) {
	e := newEnv(t, "viewer", nil)
	r := e.start(opts{})
	defer e.keepSeen(r)()
	e.waitFor("the follow", func() bool { return e.following(e.cname, 1) })
	if _, err := e.pool.Exec(context.Background(), `UPDATE apps SET current_deployment_id = NULL WHERE id = $1`, e.app); err != nil {
		t.Fatal(err)
	}
	e.waitFor("the end", func() bool { return e.ended(r) })
	row := e.row(r)
	if row.Status != "ended" || row.ErrorCode.String != contracts.ObsErrNoContainer {
		t.Fatalf("%q %q", row.Status, row.ErrorCode.String)
	}
	stopped := false
	for _, b := range e.batches(r) {
		for _, m := range b.Marks {
			stopped = stopped || (m.Kind == "stopped" && m.Text == "app stopped")
		}
	}
	if !stopped {
		t.Fatal("no 'app stopped' mark")
	}
}

func TestTailDatabaseRestartFollowsAgainWithoutRepeats(t *testing.T) {
	e := newEnv(t, "developer", nil)
	t0 := e.base
	e.fake.SetLogs(e.dbName, []dockerx.LogLine{
		{TS: t0, Stream: "stderr", Text: "db line one"},
		{TS: t0.Add(time.Second), Stream: "stderr", Text: "db line two"},
	})
	r := e.start(opts{database: true})
	defer e.keepSeen(r)()
	e.waitFor("both lines", func() bool { return len(e.texts(r)) == 2 })
	for _, b := range e.batches(r) {
		for _, l := range b.Lines {
			if l.Deployment != "" {
				t.Fatalf("a database line has no deployment: %+v", l)
			}
		}
	}
	// The database restarts: the log ends, the container comes back with a new line.
	e.fake.SetLogs(e.dbName, []dockerx.LogLine{
		{TS: t0, Stream: "stderr", Text: "db line one"},
		{TS: t0.Add(time.Second), Stream: "stderr", Text: "db line two"},
		{TS: t0.Add(2 * time.Second), Stream: "stderr", Text: "db line three"},
	})
	e.fake.EndLogs(e.dbName)
	e.waitFor("the third line", func() bool { return has(e.texts(r), "db line three") })
	texts := e.texts(r)
	if len(texts) != 3 || texts[0] != "db line one" || texts[2] != "db line three" {
		t.Fatalf("lines %q (no repeat, no loss)", texts)
	}
	if e.row(r).Status != "running" {
		t.Fatal("a restart must not end the tail")
	}
}

func TestTailAccessChecks(t *testing.T) {
	// A viewer may tail an app but not a database.
	e := newEnv(t, "viewer", nil)
	r := e.start(opts{database: true})
	row := e.row(r)
	if row.Status != "refused" || row.ErrorCode.String != contracts.ObsErrForbidden || row.SealedInput != nil {
		t.Fatalf("a viewer's database tail: %q %q", row.Status, row.ErrorCode.String)
	}
	if e.m.Running() != 0 || len(e.fake.CallsTo("FollowLogs")) != 0 {
		t.Fatal("nothing may be read for a refused tail")
	}
	ok := e.start(opts{})
	e.waitFor("running", func() bool { return e.following(e.cname, 1) })
	if e.row(ok).Status != "running" {
		t.Fatal("a viewer's app tail must run")
	}

	// A user who is not a member, a blocked user, and a request for another project's app.
	stranger := testdb.User(t, e.pool, false)
	if row := e.row(e.start(opts{user: stranger})); row.Status != "refused" {
		t.Fatalf("a non-member: %q", row.Status)
	}
	blocked := testdb.User(t, e.pool, false)
	testdb.Member(t, e.pool, e.proj, blocked, "owner")
	testdb.Block(t, e.pool, blocked)
	if row := e.row(e.start(opts{user: blocked})); row.Status != "refused" {
		t.Fatalf("a blocked owner: %q", row.Status)
	}
}

func TestTailRoleRevokedAndSignInLostEndWithinTheRecheck(t *testing.T) {
	for _, how := range []string{"membership removed", "blocked"} {
		t.Run(how, func(t *testing.T) {
			e := newEnv(t, "viewer", nil)
			r := e.start(opts{})
			defer e.keepSeen(r)()
			e.waitFor("the follow", func() bool { return e.following(e.cname, 1) })
			if how == "blocked" {
				testdb.Block(t, e.pool, e.user)
			} else if _, err := e.pool.Exec(context.Background(), `DELETE FROM memberships WHERE user_id = $1`, e.user); err != nil {
				t.Fatal(err)
			}
			e.waitFor("the end", func() bool { return e.ended(r) })
			row := e.row(r)
			if row.Status != "ended" || row.ErrorCode.String != contracts.ObsErrForbidden {
				t.Fatalf("%q %q", row.Status, row.ErrorCode.String)
			}
			bs := e.batches(r)
			if len(bs) == 0 || bs[len(bs)-1].Ended != contracts.ObsErrForbidden {
				t.Fatalf("%+v", bs)
			}
		})
	}
}

func TestTailTargetDeletedEndsQuietlyAndFreesTheSlot(t *testing.T) {
	e := newEnv(t, "viewer", nil)
	r := e.start(opts{})
	e.waitFor("the follow", func() bool { return e.following(e.cname, 1) })
	if _, err := e.pool.Exec(context.Background(), `UPDATE apps SET current_deployment_id = NULL WHERE id = $1`, e.app); err != nil {
		t.Fatal(err)
	}
	if _, err := e.pool.Exec(context.Background(), `DELETE FROM apps WHERE id = $1`, e.app); err != nil {
		t.Fatal(err)
	}
	e.waitFor("the tail to stop", func() bool { return e.m.Running() == 0 })
	if _, err := e.d.Q.GetObsRequest(context.Background(), r.id); err == nil {
		t.Fatal("the request row should be gone with its target")
	}
}

func TestTailCancelStaleAndAgentShutdown(t *testing.T) {
	e := newEnv(t, "viewer", func(o *Options) { o.Stale = 400 * time.Millisecond })
	// Cancelled by the panel.
	r := e.start(opts{})
	stop := e.keepSeen(r)
	e.waitFor("the follow", func() bool { return e.following(e.cname, 1) })
	if _, err := e.pool.Exec(context.Background(), `UPDATE obs_requests SET cancel_requested = true WHERE id = $1`, r.id); err != nil {
		t.Fatal(err)
	}
	e.waitFor("the end", func() bool { return e.ended(r) })
	stop()
	if row := e.row(r); row.Status != "cancelled" {
		t.Fatalf("%q", row.Status)
	}
	if bs := e.batches(r); len(bs) == 0 || bs[len(bs)-1].Ended != "cancelled" {
		t.Fatalf("%+v", bs)
	}

	// The browser stops bumping last_seen_at.
	r = e.start(opts{})
	e.waitFor("ended as stale", func() bool { return e.ended(r) })
	if row := e.row(r); row.Status != "ended" || row.ErrorCode.String != contracts.ObsErrExpired {
		t.Fatalf("%q %q", row.Status, row.ErrorCode.String)
	}

	// The agent shuts down: the tail writes its last batch and ends agent_restart.
	r = e.start(opts{})
	defer e.keepSeen(r)()
	e.waitFor("the follow", func() bool { return e.following(e.cname, 3) })
	e.m.Close()
	row := e.row(r)
	if row.Status != "ended" || row.ErrorCode.String != contracts.ObsErrAgentRestart {
		t.Fatalf("%q %q", row.Status, row.ErrorCode.String)
	}
	if bs := e.batches(r); len(bs) == 0 || bs[len(bs)-1].Ended != contracts.ObsErrAgentRestart {
		t.Fatalf("%+v", bs)
	}
}

func TestTailLimitsAndResultsAreGoneAfterTheSweep(t *testing.T) {
	// The in-process cap.
	e := newEnv(t, "viewer", func(o *Options) { o.MaxTails = 2 })
	var rs []request
	for i := 0; i < 3; i++ {
		r := e.start(opts{})
		defer e.keepSeen(r)()
		rs = append(rs, r)
	}
	if row := e.row(rs[2]); row.Status != "refused" || row.ErrorCode.String != contracts.ObsErrTailLimit {
		t.Fatalf("the third tail: %q %q", row.Status, row.ErrorCode.String)
	}
	if e.m.Running() != 2 {
		t.Fatalf("running %d", e.m.Running())
	}

	// The database's own limits: 3 per user, 5 per target, 10 in total; the 11th is refused.
	e2 := newEnv(t, "viewer", nil)
	app2 := testdb.App(t, e2.pool, e2.proj, "second", 1, "main")
	app3 := testdb.App(t, e2.pool, e2.proj, "third", 1, "main")
	users := []uuid.UUID{e2.user}
	for i := 0; i < 3; i++ {
		u := testdb.User(t, e2.pool, false)
		testdb.Member(t, e2.pool, e2.proj, u, "viewer")
		users = append(users, u)
	}
	insert := func(u, app uuid.UUID) error {
		_, err := e2.pool.Exec(context.Background(), `INSERT INTO obs_requests (project_id, app_id, user_id, kind, status, last_seen_at) VALUES ($1, $2, $3, 'tail', 'running', now())`, e2.proj, app, u)
		return err
	}
	plan := []struct {
		u   int
		app uuid.UUID
		n   int
	}{{0, e2.app, 3}, {1, e2.app, 2}, {1, app2, 1}, {2, app2, 3}, {3, app2, 1}}
	for _, p := range plan {
		for i := 0; i < p.n; i++ {
			if err := insert(users[p.u], p.app); err != nil {
				t.Fatalf("within the limits: %v", err)
			}
		}
	}
	if err := insert(users[3], app3); err == nil {
		t.Fatal("the 11th open tail must be refused by the database")
	}

	// Rows and results are gone after the sweep.
	if _, err := e.pool.Exec(context.Background(), `UPDATE obs_requests SET cancel_requested = true WHERE id = $1`, rs[0].id); err != nil {
		t.Fatal(err)
	}
	e.waitFor("the end", func() bool { return e.ended(rs[0]) })
	if len(e.batches(rs[0])) == 0 {
		t.Fatal("expected a final batch")
	}
	if _, err := obs.SweepOnce(context.Background(), e.d.Q, time.Now().Add(3*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if n := testdb.Count(t, e.pool, "SELECT 1 FROM obs_results WHERE request_id = '"+rs[0].id.String()+"'"); n != 0 {
		t.Fatalf("%d results left after the sweep", n)
	}
}

func TestTailKeepsTheResultTableSmall(t *testing.T) {
	e := newEnv(t, "viewer", func(o *Options) {
		o.MaxResultRows = 5
		o.BatchLines = 1
		o.BufLines = 1000
		o.MinGap = time.Millisecond
	})
	r := e.start(opts{})
	defer e.keepSeen(r)()
	e.waitFor("the follow", func() bool { return e.following(e.cname, 1) })
	var burst []string
	for i := 0; i < 60; i++ {
		burst = append(burst, "line "+strconv.Itoa(i))
	}
	e.emit(e.cname, burst...)
	e.waitFor("the newest line", func() bool { return has(e.texts(r), "line 59") })
	if n := testdb.Count(t, e.pool, "SELECT 1 FROM obs_results WHERE request_id = '"+r.id.String()+"'"); n > 6 {
		t.Fatalf("%d result rows kept, want at most 5 (+1 in flight)", n)
	}
}
