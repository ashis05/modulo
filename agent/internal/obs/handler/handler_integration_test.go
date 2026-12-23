//go:build integration

package handler

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ashis05/modulo/agent/internal/config"
	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/agent/internal/deps"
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

const appSecret = "hunter2-S3cr3t-Value"

// syncBuf is a log sink the tests can read.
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
	h      *Handler
	sealer *obs.FakeSealer
	loki   *obs.FakeLogStore
	prom   *obs.FakeMetricStore
	logs   *syncBuf
	proj   uuid.UUID
	user   uuid.UUID // a member with the role given to newEnv
	app    uuid.UUID
	dep    uuid.UUID // the app's live deployment
	dbID   uuid.UUID
	now    time.Time
	cname  string // the app's container
	dbName string // the database's container
}

func newEnv(t *testing.T, role string) *env {
	t.Helper()
	pool, _ := testdb.New(t)
	sealer, err := obs.NewFakeSealer(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	logs := &syncBuf{}
	e := &env{t: t, pool: pool, sealer: sealer, loki: &obs.FakeLogStore{}, prom: &obs.FakeMetricStore{}, logs: logs, now: time.Now().UTC().Truncate(time.Hour)}
	e.d = deps.Deps{Pool: pool, Q: db.New(pool), Config: config.Config{DeployGrace: 30 * time.Second, LokiURL: "http://loki:3100", PrometheusURL: "http://prometheus:9090"},
		Log: slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))}
	e.proj = testdb.Project(t, pool, "p-"+uuid.NewString()[:8])
	e.user = testdb.User(t, pool, false)
	testdb.Member(t, pool, e.proj, e.user, role)
	testdb.Installation(t, pool, 1, 1, "acme/a")
	e.app = testdb.App(t, pool, e.proj, "web", 1, "main")
	build := testdb.Build(t, pool, e.app)
	e.dep = uuid.MustParse("00000000-0000-4000-8000-0000aaaaaaaa")
	e.cname = "modulo-web-aaaaaaaa"
	if _, err := pool.Exec(context.Background(), `INSERT INTO deployments (id, app_id, build_id, trigger, status, image_ref, container_name, created_at, started_at, live_at)
		VALUES ($1, $2, $3, 'manual', 'live', 'img', $4, $5, $5, $5)`, e.dep, e.app, build, e.cname, e.now.Add(-6*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(context.Background(), `INSERT INTO databases (project_id, slug, kind, version, memory_mb, cpu_millis, disk_quota_mb)
		VALUES ($1, 'main-pg', 'postgres', '17', 256, 500, 512) RETURNING id, container_name`, e.proj).Scan(&e.dbID, &e.dbName); err != nil {
		t.Fatal(err)
	}
	e.h = New(e.d)
	e.h.Logs, e.h.Metrics, e.h.Sealer = e.loki, e.prom, sealer
	e.h.Poll = 30 * time.Millisecond
	e.h.Now = func() time.Time { return e.now }
	e.h.LoadRedactor = func(context.Context, obs.Target) (obs.Redactor, error) { return redact.New([]string{appSecret}), nil }
	return e
}

type request struct {
	id  uuid.UUID
	prv *[32]byte
	job db.Job
}

type opts struct {
	user      uuid.UUID
	database  bool
	jobType   string // default from kind
	jobUser   *uuid.UUID
	jobProj   *uuid.UUID
	noKey     bool
	badInput  bool
	createdAt time.Time
}

// submit plays the panel: seal the input to the agent, insert the request and a job row.
func (e *env) submit(kind contracts.ObsKind, in contracts.ObsRequestInput, o opts) request {
	e.t.Helper()
	pub, prv, _ := box.GenerateKey(rand.Reader)
	if !o.noKey {
		in.ResultKey = base64.StdEncoding.EncodeToString(pub[:])
	}
	raw, _ := json.Marshal(in)
	if o.badInput {
		raw = []byte("{not json")
	}
	sealed, keyID, err := e.sealer.SealInput(raw)
	if err != nil {
		e.t.Fatal(err)
	}
	user := o.user
	if user == uuid.Nil {
		user = e.user
	}
	p := db.InsertObsRequestParams{ProjectID: e.proj, UserID: uuid.NullUUID{UUID: user, Valid: true}, Kind: string(kind),
		SealedInput: sealed, KeyID: pgtype.Text{String: keyID, Valid: true}}
	if o.database {
		p.DatabaseID = uuid.NullUUID{UUID: e.dbID, Valid: true}
	} else {
		p.AppID = uuid.NullUUID{UUID: e.app, Valid: true}
	}
	r, err := e.d.Q.InsertObsRequest(context.Background(), p)
	if err != nil {
		e.t.Fatal(err)
	}
	jt := o.jobType
	if jt == "" {
		jt = string(kind.JobType())
	}
	payload, _ := json.Marshal(contracts.ObsRequestPayload{RequestID: r.ID.String()})
	ju, jp := user, e.proj
	if o.jobUser != nil {
		ju = *o.jobUser
	}
	if o.jobProj != nil {
		jp = *o.jobProj
	}
	var job db.Job
	if err := e.pool.QueryRow(context.Background(),
		`INSERT INTO jobs (type, payload, project_id, requested_by) VALUES ($1, $2::jsonb, $3, $4) RETURNING id, type, payload, project_id, requested_by, status, attempts`,
		jt, string(payload), jp, ju).Scan(&job.ID, &job.Type, &job.Payload, &job.ProjectID, &job.RequestedBy, &job.Status, &job.Attempts); err != nil {
		e.t.Fatal(err)
	}
	return request{id: r.ID, prv: prv, job: job}
}

func (e *env) run(r request) {
	e.t.Helper()
	var err error
	if r.job.Type == string(contracts.JobMetricsQuery) {
		err = e.h.MetricsQuery(context.Background(), r.job)
	} else {
		err = e.h.LogsQuery(context.Background(), r.job)
	}
	if err != nil {
		e.t.Fatalf("handler error: %v", err)
	}
}

func (e *env) row(r request) db.ObsRequest {
	e.t.Helper()
	row, err := e.d.Q.GetObsRequest(context.Background(), r.id)
	if err != nil {
		e.t.Fatal(err)
	}
	return row
}

// open reads the sealed result with the request's key.
func (e *env) open(r request) []byte {
	e.t.Helper()
	var sealed []byte
	if err := e.pool.QueryRow(context.Background(), `SELECT sealed_body FROM obs_results WHERE request_id = $1 AND seq = 0`, r.id).Scan(&sealed); err != nil {
		e.t.Fatalf("no result: %v", err)
	}
	plain, ok := box.OpenAnonymous(nil, sealed, publicOf(r.prv), r.prv)
	if !ok {
		e.t.Fatal("cannot open the result with the request's key")
	}
	return plain
}

func (e *env) hasResult(r request) bool {
	return testdb.Count(e.t, e.pool, "SELECT 1 FROM obs_results WHERE request_id = '"+r.id.String()+"'") > 0
}

func (e *env) logsResult(r request) contracts.ObsLogsResult {
	e.t.Helper()
	var res contracts.ObsLogsResult
	if err := json.Unmarshal(e.open(r), &res); err != nil {
		e.t.Fatal(err)
	}
	return res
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

func (e *env) lines(texts ...string) {
	for i, tx := range texts {
		e.loki.Lines = append(e.loki.Lines, obs.RawLine{TS: e.now.Add(-time.Duration(len(texts)-i) * time.Minute), Container: e.cname, Stream: "stdout", Text: tx})
	}
}

func requireRefused(t *testing.T, e *env, r request, code string) {
	t.Helper()
	row := e.row(r)
	if row.Status != "refused" || row.ErrorCode.String != code {
		t.Fatalf("status %q code %q, want refused %q", row.Status, row.ErrorCode.String, code)
	}
	if row.SealedInput != nil {
		t.Fatal("sealed input kept")
	}
	if e.hasResult(r) {
		t.Fatal("a refused request has a result")
	}
}

func TestLogsEndToEnd(t *testing.T) {
	e := newEnv(t, "viewer")
	e.lines("boot ok", "password="+appSecret+" connected", "request GET /a")
	e.loki.Lines = append(e.loki.Lines, obs.HostileLines("modulo-other-12345678", e.now.Add(-time.Minute))...)
	r := e.submit(contracts.ObsKindLogs, contracts.ObsRequestInput{Range: "1h"}, opts{})
	e.run(r)
	row := e.row(r)
	if row.Status != "done" || row.SealedInput != nil || row.RowCount.Int32 != 3 {
		t.Fatalf("%+v", row)
	}
	res := e.logsResult(r)
	if len(res.Lines) != 3 || res.Lines[0].Text != "request GET /a" || res.Lines[1].Text != "password=[redacted] connected" {
		t.Fatalf("%+v", res.Lines)
	}
	for _, l := range res.Lines {
		if l.Stream != "" || l.Deployment != "aaaaaaaa" {
			t.Fatalf("history line: stream %q deployment %q", l.Stream, l.Deployment)
		}
	}
	// Only the request's own key opens it.
	var sealed []byte
	_ = e.pool.QueryRow(context.Background(), `SELECT sealed_body FROM obs_results WHERE request_id = $1`, r.id).Scan(&sealed)
	_, otherPrv, _ := box.GenerateKey(rand.Reader)
	if _, ok := box.OpenAnonymous(nil, sealed, publicOf(otherPrv), otherPrv); ok {
		t.Fatal("another key opened the result")
	}
	if bytes.Contains(sealed, []byte("hunter2")) || bytes.Contains(sealed, []byte("request GET")) {
		t.Fatal("the stored body is not sealed")
	}
	// The result expires.
	if _, err := e.pool.Exec(context.Background(), `UPDATE obs_results SET expires_at = now() - interval '1 second'`); err != nil {
		t.Fatal(err)
	}
	if _, err := obs.SweepOnce(context.Background(), e.d.Q, time.Now()); err != nil {
		t.Fatal(err)
	}
	if e.hasResult(r) {
		t.Fatal("expired result kept")
	}
	// A planted env value never appears anywhere in the body or the logs.
	if strings.Contains(e.logs.String(), "hunter2") {
		t.Fatal("secret in agent logs")
	}
}

func TestStreamFilterIsIgnoredInHistory(t *testing.T) {
	e := newEnv(t, "viewer")
	e.lines("a", "b")
	e.loki.Lines[0].Stream = "stderr"
	for _, stream := range []string{"", "stdout", "stderr"} {
		r := e.submit(contracts.ObsKindLogs, contracts.ObsRequestInput{Range: "1h", Stream: stream}, opts{})
		e.run(r)
		res := e.logsResult(r)
		if len(res.Lines) != 2 || res.Lines[0].Stream != "" || res.Lines[1].Stream != "" {
			t.Fatalf("stream %q: %+v", stream, res.Lines)
		}
	}
	r := e.submit(contracts.ObsKindLogs, contracts.ObsRequestInput{Range: "1h", Stream: "stdin"}, opts{})
	e.run(r)
	if row := e.row(r); row.Status != "failed" || row.ErrorCode.String != contracts.ObsErrBadRequest {
		t.Fatalf("%+v", row)
	}
}

func TestSearchRunsOverRedactedLines(t *testing.T) {
	e := newEnv(t, "viewer")
	e.lines("one "+appSecret, "two plain", "Three PLAIN")
	search := func(s string, cs bool) []string {
		r := e.submit(contracts.ObsKindLogs, contracts.ObsRequestInput{Range: "1h", Search: s, CaseSensitive: cs}, opts{})
		e.run(r)
		var out []string
		for _, l := range e.logsResult(r).Lines {
			out = append(out, l.Text)
		}
		return out
	}
	if got := search("plain", false); len(got) != 2 {
		t.Fatalf("%v", got)
	}
	if got := search("plain", true); len(got) != 1 {
		t.Fatalf("%v", got)
	}
	if got := search(appSecret, false); len(got) != 0 {
		t.Fatalf("a hidden value matched: %v", got)
	}
	if got := search("[redacted]", false); len(got) != 1 || got[0] != "one [redacted]" {
		t.Fatalf("%v", got)
	}
	// The stored request never holds the text (it is only in sealed_input, nulled).
	if n := testdb.Count(t, e.pool, "SELECT 1 FROM obs_requests WHERE sealed_input IS NOT NULL"); n != 0 {
		t.Fatalf("%d inputs kept", n)
	}
	for _, c := range e.loki.Calls {
		if strings.Contains(c.Selector, "plain") || strings.Contains(c.Selector, "hunter2") {
			t.Fatal("the search reached the Loki query")
		}
	}
}

func TestRefusals(t *testing.T) {
	// A viewer reads an app's logs and any database's metrics, never a database's logs.
	e := newEnv(t, "viewer")
	e.lines("hello")
	e.prom.Func = func(q obs.MetricQuery) ([]obs.MetricSeries, error) { return nil, nil }
	requireRefused(t, e, func() request {
		r := e.submit(contracts.ObsKindLogs, contracts.ObsRequestInput{Range: "1h"}, opts{database: true})
		e.run(r)
		return r
	}(), contracts.ObsErrForbidden)
	if len(e.loki.Calls) != 0 {
		t.Fatal("Loki was called for a refused request")
	}
	m := e.submit(contracts.ObsKindMetrics, contracts.ObsRequestInput{Range: "1h"}, opts{database: true})
	e.run(m)
	if row := e.row(m); row.Status != "done" {
		t.Fatalf("a viewer's metrics of a database: %+v", row)
	}
	if a := e.submit(contracts.ObsKindLogs, contracts.ObsRequestInput{Range: "1h"}, opts{}); true {
		e.run(a)
		if e.row(a).Status != "done" {
			t.Fatal("a viewer's app logs refused")
		}
	}

	// A developer reads a database's logs.
	dev := testdb.User(t, e.pool, false)
	testdb.Member(t, e.pool, e.proj, dev, "developer")
	r := e.submit(contracts.ObsKindLogs, contracts.ObsRequestInput{Range: "1h"}, opts{database: true, user: dev})
	e.run(r)
	if row := e.row(r); row.Status != "done" {
		t.Fatalf("developer database logs: %+v", row)
	}

	// Blocked, no longer allow-listed, not a member, a platform admin who is not a member
	// (admins pass Allowed), a mismatched job.
	blocked := testdb.User(t, e.pool, false)
	testdb.Member(t, e.pool, e.proj, blocked, "owner")
	testdb.Block(t, e.pool, blocked)
	r = e.submit(contracts.ObsKindLogs, contracts.ObsRequestInput{Range: "1h"}, opts{user: blocked})
	e.run(r)
	requireRefused(t, e, r, contracts.ObsErrForbidden)

	gone := testdb.User(t, e.pool, false)
	testdb.Member(t, e.pool, e.proj, gone, "owner")
	testdb.DropAllow(t, e.pool, gone)
	r = e.submit(contracts.ObsKindLogs, contracts.ObsRequestInput{Range: "1h"}, opts{user: gone})
	e.run(r)
	requireRefused(t, e, r, contracts.ObsErrForbidden)

	stranger := testdb.User(t, e.pool, false)
	r = e.submit(contracts.ObsKindLogs, contracts.ObsRequestInput{Range: "1h"}, opts{user: stranger})
	e.run(r)
	requireRefused(t, e, r, contracts.ObsErrForbidden)

	// The job's project is another project's: the target is not that project's.
	other := testdb.Project(t, e.pool, "other-"+uuid.NewString()[:8])
	testdb.Member(t, e.pool, other, e.user, "owner")
	r = e.submit(contracts.ObsKindLogs, contracts.ObsRequestInput{Range: "1h"}, opts{jobProj: &other})
	e.run(r)
	requireRefused(t, e, r, contracts.ObsErrForbidden)

	// The job was queued for someone else, or is of the wrong type.
	r = e.submit(contracts.ObsKindLogs, contracts.ObsRequestInput{Range: "1h"}, opts{jobUser: &dev})
	e.run(r)
	requireRefused(t, e, r, contracts.ObsErrForbidden)
	r = e.submit(contracts.ObsKindLogs, contracts.ObsRequestInput{Range: "1h"}, opts{jobType: "metrics_query"})
	if err := e.h.LogsQuery(context.Background(), r.job); err != nil {
		t.Fatal(err)
	}
	requireRefused(t, e, r, contracts.ObsErrBadRequest)

	// A role revoked after the request was made.
	late := testdb.User(t, e.pool, false)
	testdb.Member(t, e.pool, e.proj, late, "viewer")
	r = e.submit(contracts.ObsKindLogs, contracts.ObsRequestInput{Range: "1h"}, opts{user: late})
	if _, err := e.pool.Exec(context.Background(), `DELETE FROM memberships WHERE user_id = $1`, late); err != nil {
		t.Fatal(err)
	}
	e.run(r)
	requireRefused(t, e, r, contracts.ObsErrForbidden)
}

func TestRateLimit(t *testing.T) {
	e := newEnv(t, "viewer")
	e.h.RatePerMin = 3
	e.lines("x")
	var last request
	for i := 0; i < 4; i++ {
		last = e.submit(contracts.ObsKindLogs, contracts.ObsRequestInput{Range: "1h"}, opts{})
		e.run(last)
	}
	// The h.Now clock is fixed in the past of the database clock; the count uses it.
	e.h.Now = time.Now
	r := e.submit(contracts.ObsKindLogs, contracts.ObsRequestInput{Range: "1h"}, opts{})
	e.run(r)
	requireRefused(t, e, r, contracts.ObsErrBusy)
}

func TestDeletedAndRecreatedTwinSeesNothingOfTheOldOne(t *testing.T) {
	e := newEnv(t, "viewer")
	e.lines("old app secret-ish line")
	// Delete the app and make another with the same slug (new id, no deployments yet).
	if _, err := e.pool.Exec(context.Background(), `DELETE FROM apps WHERE id = $1`, e.app); err != nil {
		t.Fatal(err)
	}
	e.app = testdb.App(t, e.pool, e.proj, "web", 1, "main")
	r := e.submit(contracts.ObsKindLogs, contracts.ObsRequestInput{Range: "7d"}, opts{})
	e.run(r)
	res := e.logsResult(r)
	if len(res.Lines) != 0 || !res.NoContainer {
		t.Fatalf("%+v", res)
	}
	if len(e.loki.Calls) != 0 {
		t.Fatal("Loki was asked about a target with no container")
	}
	// With its own deployment (another id, another container name) the old lines stay invisible
	// even if the server returns them (it ignores the selector).
	build := testdb.Build(t, e.pool, e.app)
	if _, err := e.pool.Exec(context.Background(), `INSERT INTO deployments (id, app_id, build_id, trigger, status, image_ref, container_name, created_at, started_at, live_at)
		VALUES ('00000000-0000-4000-8000-0000bbbbbbbb', $1, $2, 'manual', 'live', 'img', 'modulo-web-bbbbbbbb', $3, $3, $3)`, e.app, build, e.now.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	e.loki.ReturnUnselected = true
	r = e.submit(contracts.ObsKindLogs, contracts.ObsRequestInput{Range: "7d"}, opts{})
	e.run(r)
	if res := e.logsResult(r); len(res.Lines) != 0 {
		t.Fatalf("old lines leaked: %+v", res.Lines)
	}
}

func TestBackendDownRedactionFailureAndNotConfigured(t *testing.T) {
	e := newEnv(t, "viewer")
	e.lines("x")
	e.loki.Err = fmt.Errorf("connection refused: loki:3100 query={container=...} body=%s", appSecret)
	r := e.submit(contracts.ObsKindLogs, contracts.ObsRequestInput{Range: "1h"}, opts{})
	e.run(r)
	if row := e.row(r); row.Status != "failed" || row.ErrorCode.String != contracts.ObsErrBackendUnavailable || e.hasResult(r) {
		t.Fatalf("%+v", row)
	}
	e.prom.Err = fmt.Errorf("prometheus down")
	r = e.submit(contracts.ObsKindMetrics, contracts.ObsRequestInput{Range: "1h"}, opts{})
	e.run(r)
	// Prometheus down is a normal answer with unavailable set, not a failure.
	if row := e.row(r); row.Status != "done" || row.ErrorCode.Valid {
		t.Fatalf("%+v", row)
	}
	var down contracts.ObsMetricsResult
	if err := json.Unmarshal(e.open(r), &down); err != nil || !down.Unavailable || len(down.Series) != 0 {
		t.Fatalf("metrics with Prometheus down: %+v %v", down, err)
	}
	e.loki.Err, e.prom.Err = nil, nil

	// Redaction values that cannot be loaded: a fixed code and not one line.
	e.loki.Calls = nil
	e.h.LoadRedactor = func(context.Context, obs.Target) (obs.Redactor, error) {
		return nil, fmt.Errorf("cannot open %s", appSecret)
	}
	r = e.submit(contracts.ObsKindLogs, contracts.ObsRequestInput{Range: "1h"}, opts{})
	e.run(r)
	if row := e.row(r); row.Status != "failed" || row.ErrorCode.String != codeRedaction || e.hasResult(r) {
		t.Fatalf("%+v", row)
	}
	e.h.LoadRedactor = func(context.Context, obs.Target) (obs.Redactor, error) { return nil, nil } // a nil redactor is a failure too
	r = e.submit(contracts.ObsKindLogs, contracts.ObsRequestInput{Range: "1h"}, opts{})
	e.run(r)
	if row := e.row(r); row.ErrorCode.String != codeRedaction || e.hasResult(r) {
		t.Fatalf("%+v", row)
	}
	if len(e.loki.Calls) != 0 {
		t.Fatal("Loki was read although the values to hide were not known")
	}

	// URLs unset.
	e.h.Logs, e.h.Metrics = nil, nil
	for _, k := range []contracts.ObsKind{contracts.ObsKindLogs, contracts.ObsKindMetrics} {
		r = e.submit(k, contracts.ObsRequestInput{Range: "1h"}, opts{})
		e.run(r)
		if row := e.row(r); row.Status != "failed" || row.ErrorCode.String != contracts.ObsErrNotConfigured {
			t.Fatalf("%+v", row)
		}
	}
	if s := e.logs.String(); strings.Contains(s, "hunter2") || strings.Contains(s, "connection refused") {
		t.Fatal("error text or secret in the agent log")
	}
}

func TestBadInputs(t *testing.T) {
	e := newEnv(t, "viewer")
	e.lines("x")
	for name, o := range map[string]struct {
		in contracts.ObsRequestInput
		o  opts
	}{
		"no key":           {contracts.ObsRequestInput{Range: "1h"}, opts{noKey: true}},
		"garbage input":    {contracts.ObsRequestInput{Range: "1h"}, opts{badInput: true}},
		"bad range":        {contracts.ObsRequestInput{Range: "13h"}, opts{}},
		"no range":         {contracts.ObsRequestInput{}, opts{}},
		"range and from":   {contracts.ObsRequestInput{Range: "1h", From: "2026-01-01T00:00:00Z", To: "2026-01-02T00:00:00Z"}, opts{}},
		"bad search":       {contracts.ObsRequestInput{Range: "1h", Search: "a\nb"}, opts{}},
		"long search":      {contracts.ObsRequestInput{Range: "1h", Search: strings.Repeat("a", 201)}, opts{}},
		"bad cursor":       {contracts.ObsRequestInput{Range: "1h", Cursor: "nope"}, opts{}},
		"cursor outside":   {contracts.ObsRequestInput{Range: "1h", Cursor: cursor{TS: time.Now().Add(-48 * time.Hour)}.encode()}, opts{}},
		"metrics bad span": {contracts.ObsRequestInput{Range: "30d"}, opts{}},
	} {
		kind := contracts.ObsKindLogs
		if name == "metrics bad span" {
			kind = contracts.ObsKindMetrics
		}
		r := e.submit(kind, o.in, o.o)
		e.run(r)
		row := e.row(r)
		if row.Status != "failed" || row.ErrorCode.String != contracts.ObsErrBadRequest || e.hasResult(r) || row.SealedInput != nil {
			t.Errorf("%s: %+v", name, row)
		}
	}
}

func TestBodyOverOneMiBTruncatesWithACursorAndPagesToTheEnd(t *testing.T) {
	e := newEnv(t, "viewer")
	e.h.Limits = DefaultLimits()
	line := strings.Repeat("x", 3900)
	const total = 400 // 400 x ~4 KB is more than 1 MiB and fewer than 500 lines
	for i := 0; i < total; i++ {
		e.loki.Lines = append(e.loki.Lines, obs.RawLine{TS: e.now.Add(-time.Duration(i+1) * time.Second), Container: e.cname, Text: fmt.Sprintf("%04d%s", i, line)})
	}
	seen := map[string]bool{}
	cur := ""
	for page := 0; ; page++ {
		if page > 5 {
			t.Fatal("too many pages")
		}
		r := e.submit(contracts.ObsKindLogs, contracts.ObsRequestInput{Range: "1h", Cursor: cur}, opts{})
		e.run(r)
		if row := e.row(r); row.Status != "done" {
			t.Fatalf("%+v", row)
		}
		plain := e.open(r)
		if len(plain) > contracts.ObsResultMaxBytes {
			t.Fatalf("body %d bytes", len(plain))
		}
		var res contracts.ObsLogsResult
		_ = json.Unmarshal(plain, &res)
		for _, l := range res.Lines {
			if seen[l.Text[:4]] {
				t.Fatalf("repeated line %s", l.Text[:4])
			}
			seen[l.Text[:4]] = true
		}
		if page == 0 && (!res.Truncated || res.Cursor == "" || len(res.Lines) >= total) {
			t.Fatalf("first page: truncated=%v cursor=%q lines=%d", res.Truncated, res.Cursor, len(res.Lines))
		}
		if res.Cursor == "" {
			break
		}
		cur = res.Cursor
	}
	if len(seen) != total {
		t.Fatalf("saw %d of %d lines", len(seen), total)
	}
}

func TestCancelStopsASlowQuery(t *testing.T) {
	e := newEnv(t, "viewer")
	e.lines("x")
	e.loki.Latency = 10 * time.Second
	r := e.submit(contracts.ObsKindLogs, contracts.ObsRequestInput{Range: "1h"}, opts{})
	go func() {
		time.Sleep(200 * time.Millisecond)
		_, _ = e.pool.Exec(context.Background(), `UPDATE obs_requests SET cancel_requested = true WHERE id = $1`, r.id)
	}()
	start := time.Now()
	e.run(r)
	if time.Since(start) > 5*time.Second {
		t.Fatalf("cancel took %s", time.Since(start))
	}
	if row := e.row(r); row.Status != "cancelled" || e.hasResult(r) {
		t.Fatalf("%+v", row)
	}
	// Cancelled before it started: never runs.
	r = e.submit(contracts.ObsKindLogs, contracts.ObsRequestInput{Range: "1h"}, opts{})
	_, _ = e.pool.Exec(context.Background(), `UPDATE obs_requests SET cancel_requested = true WHERE id = $1`, r.id)
	e.loki.Calls = nil
	e.run(r)
	if row := e.row(r); row.Status != "cancelled" || len(e.loki.Calls) != 0 {
		t.Fatalf("%+v", row)
	}
}

func TestAgentRestartMidRequestEndsCleanly(t *testing.T) {
	e := newEnv(t, "viewer")
	e.lines("x")
	e.loki.Latency = 10 * time.Second
	r := e.submit(contracts.ObsKindLogs, contracts.ObsRequestInput{Range: "1h"}, opts{})
	ctx, cancel := context.WithCancel(context.Background())
	go func() { time.Sleep(200 * time.Millisecond); cancel() }()
	if err := e.h.LogsQuery(ctx, r.job); err != nil {
		t.Fatalf("a shutdown must not be a retry: %v", err)
	}
	if row := e.row(r); row.Status != "ended" || row.ErrorCode.String != contracts.ObsErrAgentRestart || row.SealedInput != nil {
		t.Fatalf("%+v", row)
	}
	// A request left running by a dead process is ended by the start-up sweep.
	r2 := e.submit(contracts.ObsKindLogs, contracts.ObsRequestInput{Range: "1h"}, opts{})
	_, _ = e.pool.Exec(context.Background(), `UPDATE obs_requests SET status = 'running', started_at = now() - interval '1 minute' WHERE id = $1`, r2.id)
	if _, err := e.d.Q.EndRunningObsRequestsAtStart(context.Background(), time.Now()); err != nil {
		t.Fatal(err)
	}
	if row := e.row(r2); row.Status != "ended" || row.ErrorCode.String != contracts.ObsErrAgentRestart {
		t.Fatalf("%+v", row)
	}
}

func TestDuplicateDeliveryRunsOnce(t *testing.T) {
	e := newEnv(t, "viewer")
	e.lines("x")
	r := e.submit(contracts.ObsKindLogs, contracts.ObsRequestInput{Range: "1h"}, opts{})
	e.run(r)
	calls := len(e.loki.Calls)
	e.run(r) // the same job delivered again
	if len(e.loki.Calls) != calls || e.row(r).Status != "done" {
		t.Fatal("a finished request ran again")
	}
	if n := testdb.Count(t, e.pool, "SELECT 1 FROM obs_results WHERE request_id = '"+r.id.String()+"'"); n != 1 {
		t.Fatalf("%d results", n)
	}
	// Delivered again while the row says running (the first process died): failed, not rerun.
	r2 := e.submit(contracts.ObsKindLogs, contracts.ObsRequestInput{Range: "1h"}, opts{})
	_, _ = e.pool.Exec(context.Background(), `UPDATE obs_requests SET status = 'running' WHERE id = $1`, r2.id)
	before := len(e.loki.Calls)
	e.run(r2)
	if row := e.row(r2); row.Status != "failed" || row.ErrorCode.String != contracts.ObsErrInterrupted || len(e.loki.Calls) != before {
		t.Fatalf("%+v", row)
	}
	// A payload that is not ours, or a request that does not exist, never panics or retries forever.
	if err := e.h.LogsQuery(context.Background(), db.Job{ID: 1, Type: "logs_query", Payload: []byte("{no")}); err == nil {
		t.Fatal("want a permanent error")
	}
	gone, _ := json.Marshal(contracts.ObsRequestPayload{RequestID: uuid.NewString()})
	if err := e.h.LogsQuery(context.Background(), db.Job{ID: 2, Type: "logs_query", Payload: gone}); err != nil {
		t.Fatalf("a request that was deleted is simply done: %v", err)
	}
}

// What the panel can observe of a request, for the oracle test.
type panelView struct {
	Body       string
	Status     string
	Code       string
	RowCount   int32
	Bytes      int32
	LokiCalls  string
	BodyLength int
}

func (e *env) view(r request) panelView {
	row := e.row(r)
	v := panelView{Status: row.Status, Code: row.ErrorCode.String, RowCount: row.RowCount.Int32, Bytes: row.Bytes.Int32}
	var res contracts.ObsLogsResult
	plain := e.open(r)
	_ = json.Unmarshal(plain, &res)
	v.BodyLength = len(plain)
	b, _ := json.Marshal(res)
	v.Body = string(b)
	for _, c := range e.loki.Calls {
		v.LokiCalls += fmt.Sprintf("%d|%s|%d|%d;", c.Limit, c.Selector, c.Start.UnixNano(), c.End.UnixNano())
	}
	return v
}

// The search oracle, end to end through the real handler: searching for a prefix
// of a hidden value looks exactly like searching for nonsense, to the byte.
func TestSearchOracleThroughTheRealHandler(t *testing.T) {
	build := func(searchText string, secretValue string) panelView {
		e := newEnv(t, "viewer")
		e.h.Limits = Limits{PageLines: 2, ResultMax: 1 << 20, ScanLines: 100, ScanTime: time.Minute, LokiPage: 3}
		e.h.LoadRedactor = func(context.Context, obs.Target) (obs.Redactor, error) { return redact.New([]string{secretValue}), nil }
		e.lines("boot ok", "db password="+secretValue+" connected", "request GET /a", "token "+secretValue+" refreshed",
			"request GET /b", "auth="+secretValue, "done")
		r := e.submit(contracts.ObsKindLogs, contracts.ObsRequestInput{Range: "1h", Search: searchText}, opts{})
		e.run(r)
		return e.view(r)
	}
	absent := build("zzzz-not-there", appSecret)
	for _, s := range []string{"hunter2-S3cr", "hunter2", appSecret, "3cr3t"} {
		if got := build(s, appSecret); got != absent {
			t.Fatalf("search %q is distinguishable from nonsense:\n%+v\n%+v", s, got, absent)
		}
	}
	// The same visible text with a raw value of another length: identical.
	longer := "a-much-longer-secret-value-0123456789-abcdefghijklmnopqrstuvwxyz"
	for _, s := range []string{"[redacted]", "request"} {
		a, b := build(s, appSecret), build(s, longer)
		if a != b {
			t.Fatalf("search %q: the raw length of the secret changed the answer:\n%+v\n%+v", s, a, b)
		}
	}
}

func TestMetricsResult(t *testing.T) {
	e := newEnv(t, "viewer")
	// A deployment marker and a crash marker inside the hour.
	if _, err := e.pool.Exec(context.Background(), `UPDATE deployments SET live_at = $2 WHERE id = $1`, e.dep, e.now.Add(-20*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, err := e.d.Q.InsertRuntimeEvent(context.Background(), db.InsertRuntimeEventParams{
		ProjectID: e.proj, AppID: uuid.NullUUID{UUID: e.app, Valid: true}, ContainerName: e.cname, Kind: "oom", OccurredAt: e.now.Add(-10 * time.Minute),
	}); err != nil {
		t.Fatal(err)
	}
	e.prom.Func = func(q obs.MetricQuery) ([]obs.MetricSeries, error) {
		if !strings.Contains(q.Expr, e.cname) {
			t.Errorf("query without the container: %s", q.Expr)
		}
		if q.Start.Equal(q.End) { // an instant limit query
			return []obs.MetricSeries{{Labels: map[string]string{"name": e.cname}, Points: []obs.MetricPoint{{T: q.Start, V: 512}}}}, nil
		}
		pts := []obs.MetricPoint{
			{T: q.Start, V: 1}, {T: q.Start.Add(q.Step), V: 3}, {T: q.Start.Add(3 * q.Step), V: 2}, // a gap at slot 2
		}
		return []obs.MetricSeries{
			{Labels: map[string]string{"name": e.cname}, Points: pts},
			{Labels: map[string]string{"name": "modulo-other-12345678"}, Points: []obs.MetricPoint{{T: q.Start, V: 1000}}}, // not ours
		}, nil
	}
	r := e.submit(contracts.ObsKindMetrics, contracts.ObsRequestInput{Range: "1h"}, opts{})
	e.run(r)
	if row := e.row(r); row.Status != "done" {
		t.Fatalf("%+v", row)
	}
	var res contracts.ObsMetricsResult
	if err := json.Unmarshal(e.open(r), &res); err != nil {
		t.Fatal(err)
	}
	if len(res.Series) != 4 || res.Series[0].Name != "cpu" || res.Step != 30 {
		t.Fatalf("%+v", res)
	}
	cpu := res.Series[0]
	if cpu.Points[0] == nil || *cpu.Points[0] != 1 || cpu.Points[2] != nil || cpu.Peak == nil || *cpu.Peak != 3 || cpu.Now == nil || *cpu.Now != 2 {
		t.Fatalf("cpu: %+v", cpu)
	}
	if cpu.Limit == nil || *cpu.Limit != 512 {
		t.Fatalf("limit: %v", cpu.Limit)
	}
	if res.Series[2].Limit != nil {
		t.Fatal("network has no limit")
	}
	var deploy, crash bool
	for _, m := range res.Marks {
		deploy = deploy || (m.Kind == "deploy" && m.Deployment == "aaaaaaaa")
		crash = crash || (m.Kind == "crash" && m.Text == "oom")
	}
	if !deploy || !crash {
		t.Fatalf("marks: %+v", res.Marks)
	}
	// A database has crash marks but no deploy marks, and queries only its own container.
	e.prom.Func = func(q obs.MetricQuery) ([]obs.MetricSeries, error) {
		if !strings.Contains(q.Expr, e.dbName) || strings.Contains(q.Expr, e.cname) {
			t.Errorf("database query names %s", q.Expr)
		}
		return nil, nil
	}
	r = e.submit(contracts.ObsKindMetrics, contracts.ObsRequestInput{Range: "1h"}, opts{database: true})
	e.run(r)
	if row := e.row(r); row.Status != "done" {
		t.Fatalf("%+v", row)
	}
}

func TestNothingIsLogged(t *testing.T) {
	e := newEnv(t, "viewer")
	e.lines("secret line "+appSecret, "other text zebra")
	for _, s := range []string{"", "zebra"} {
		r := e.submit(contracts.ObsKindLogs, contracts.ObsRequestInput{Range: "1h", Search: s}, opts{})
		e.run(r)
	}
	out := e.logs.String()
	for _, bad := range []string{"hunter2", "secret line", "zebra", "other text", "container=~", "modulo-web"} {
		if strings.Contains(out, bad) {
			t.Fatalf("the agent log contains %q:\n%s", bad, out)
		}
	}
	if !strings.Contains(out, "obs request") {
		t.Fatal("expected an id-and-counts log line")
	}
}
