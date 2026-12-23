//go:build integration

package dbbrowser

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ashis05/modulo/agent/internal/config"
	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/agent/internal/deps"
	"github.com/ashis05/modulo/agent/internal/dockerx"
	"github.com/ashis05/modulo/agent/internal/secrets"
	"github.com/ashis05/modulo/agent/internal/testdb"
	"github.com/ashis05/modulo/contracts"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/crypto/nacl/box"
)

const testImage = "example.test/modulo-dbq@sha256:0000000000000000000000000000000000000000000000000000000000000000"

type env struct {
	t       *testing.T
	pool    *pgxpool.Pool
	d       deps.Deps
	fake    *dockerx.Fake
	h       *Handler
	keys    *secrets.Keypair
	proj    uuid.UUID
	user    uuid.UUID
	dbid    uuid.UUID
	slug    string
	admins  []string
	adminMu sync.Mutex
}

func newEnv(t *testing.T, role string) *env {
	pool, _ := testdb.New(t)
	k, err := secrets.LoadOrCreate(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	fake := &dockerx.Fake{}
	d := deps.Deps{Pool: pool, Q: db.New(pool), Log: log, Docker: fake,
		Secrets: secrets.NewService(k, nil, log), Config: config.Config{DBQImage: testImage}}
	e := &env{t: t, pool: pool, d: d, fake: fake, keys: k, slug: "main-pg"}
	e.proj = testdb.Project(t, pool, "proj-"+uuid.NewString()[:8])
	e.user = testdb.User(t, pool, false)
	testdb.Member(t, pool, e.proj, e.user, role)
	row, err := d.Q.CreateDatabase(context.Background(), db.CreateDatabaseParams{
		ProjectID: e.proj, Slug: e.slug, Kind: "postgres", Version: "18", MemoryMb: 512, CpuMillis: 1000, DiskQuotaMb: 2048, CreatedVia: "panel",
	})
	if err != nil {
		t.Fatal(err)
	}
	e.dbid = row.ID
	ro, _, _ := d.Secrets.SealOwn([]byte("ro-secret-pw"))
	rw, _, _ := d.Secrets.SealOwn([]byte("rw-secret-pw"))
	ap, keyID, _ := d.Secrets.SealOwn([]byte("app-secret-pw"))
	_, err = pool.Exec(context.Background(), `UPDATE databases SET status='ready', sealed_password=$2, sealed_ro_password=$3, sealed_rw_password=$4, key_id=$5, image_ref='postgres:18-alpine@sha256:x' WHERE id=$1`,
		e.dbid, ap, ro, rw, keyID)
	if err != nil {
		t.Fatal(err)
	}
	e.h = New(d)
	e.h.lim = newLimiter(3, 300*time.Millisecond)
	e.h.Poll = 100 * time.Millisecond
	e.h.Admin = func(_ context.Context, _ deps.Deps, _ db.Database, script string) (string, error) {
		e.adminMu.Lock()
		e.admins = append(e.admins, script)
		e.adminMu.Unlock()
		return "", nil
	}
	return e
}

type req struct {
	id  uuid.UUID
	pub *[32]byte
	prv *[32]byte
}

// submit plays the panel: seal the input to the agent, insert the request and the job.
func (e *env) submit(in contracts.DbRequestInput, user uuid.UUID) (req, db.Job) {
	pub, prv, _ := box.GenerateKey(rand.Reader)
	in.ResultKey = base64.StdEncoding.EncodeToString(pub[:])
	raw, _ := json.Marshal(in)
	sealed, err := secrets.Seal(e.keys.Public(), raw)
	if err != nil {
		e.t.Fatal(err)
	}
	mode := "read"
	if in.Op.IsWrite() {
		mode = "write"
	}
	r, err := e.d.Q.InsertDbRequest(context.Background(), db.InsertDbRequestParams{
		ProjectID: e.proj, DatabaseID: e.dbid, UserID: uuid.NullUUID{UUID: user, Valid: true},
		Op: string(in.Op), Mode: mode, SealedInput: sealed, KeyID: pgtype.Text{String: e.keys.KeyID, Valid: true},
	})
	if err != nil {
		e.t.Fatal(err)
	}
	jt := "db_read"
	if mode == "write" {
		jt = "db_write"
	}
	payload, _ := json.Marshal(contracts.DbRequestPayload{RequestID: r.ID.String()})
	var job db.Job
	err = e.pool.QueryRow(context.Background(),
		`INSERT INTO jobs (type, payload, project_id, requested_by) VALUES ($1,$2,$3,$4) RETURNING id, type, payload, project_id, requested_by`,
		jt, payload, e.proj, user).Scan(&job.ID, &job.Type, &job.Payload, &job.ProjectID, &job.RequestedBy)
	if err != nil {
		e.t.Fatal(err)
	}
	return req{id: r.ID, pub: pub, prv: prv}, job
}

func (e *env) row(id uuid.UUID) db.DbRequest {
	r, err := e.d.Q.GetDbRequest(context.Background(), id)
	if err != nil {
		e.t.Fatal(err)
	}
	return r
}

func (e *env) result(r req, as *[32]byte, pub *[32]byte) (contracts.DbResultBody, bool) {
	var sealed []byte
	err := e.pool.QueryRow(context.Background(), `SELECT sealed_body FROM db_results WHERE request_id=$1`, r.id).Scan(&sealed)
	if err != nil {
		return contracts.DbResultBody{}, false
	}
	plain, ok := box.OpenAnonymous(nil, sealed, pub, as)
	if !ok {
		return contracts.DbResultBody{}, false
	}
	var b contracts.DbResultBody
	_ = json.Unmarshal(plain, &b)
	return b, true
}

const okLines = `{"t":"head","columns":[{"name":"n","type":"int4"}]}
{"t":"row","cells":[{"v":"42"}]}
{"t":"foot","row_count":1,"command":"SELECT 1","ms":5}
`

func okShot(e *env) {
	e.fake.OneShotFunc = func(dockerx.FakeOneShot) ([]byte, int, error) { return []byte(okLines), 0, nil }
}

func query(sql string) contracts.DbRequestInput {
	return contracts.DbRequestInput{Op: contracts.DbOpPgQuery, SQL: sql}
}

func TestReadRoundTrip(t *testing.T) {
	e := newEnv(t, "developer")
	okShot(e)
	r, job := e.submit(query("select 42 -- the secret filter 'abc'"), e.user)
	if err := e.h.Read(context.Background(), job); err != nil {
		t.Fatal(err)
	}
	row := e.row(r.id)
	if row.Status != "done" || row.ErrorCode.Valid || row.SealedInput != nil || !row.RowCount.Valid || row.RowCount.Int32 != 1 {
		t.Fatalf("row: %+v", row)
	}
	body, ok := e.result(r, r.prv, r.pub)
	if !ok || len(body.Rows) != 1 || *body.Rows[0][0].V != "42" {
		t.Fatalf("result not readable with the request's key: %+v", body)
	}
	// only the request's own key opens it
	pub2, prv2, _ := box.GenerateKey(rand.Reader)
	if _, ok := e.result(r, prv2, pub2); ok {
		t.Fatal("another key opened the result")
	}
	// the helper got the credential and the SQL on stdin only
	if len(e.fake.OneShotCalls) != 1 {
		t.Fatal("helper not run once")
	}
	c := e.fake.OneShotCalls[0]
	if p := dockerx.HelperHardeningProblems(c.Spec); len(p) != 0 {
		t.Fatalf("%v", p)
	}
	if c.Spec.Network != "proj_"+e.proj.String() || c.Spec.Image != testImage {
		t.Fatal("wrong network or image")
	}
	var dq contracts.DbqRequest
	if err := json.Unmarshal(c.Stdin, &dq); err != nil || dq.Password != "ro-secret-pw" || dq.User != "modulo_ro" || dq.Host != e.slug {
		t.Fatalf("stdin: %v %+v", err, dq)
	}
	if strings.Contains(strings.Join(c.Spec.Cmd, " ")+strings.Join(c.Spec.Env, " ")+c.Spec.Name, "secret") {
		t.Fatal("a secret reached argv, env or name")
	}
	// nothing sensitive in the request row, the job row or the audit table
	var dump string
	_ = e.pool.QueryRow(context.Background(), `SELECT coalesce((SELECT string_agg(r::text, ' ') FROM db_requests r), '') || coalesce((SELECT string_agg(j::text, ' ') FROM jobs j), '') || coalesce((SELECT string_agg(a::text, ' ') FROM audit_log a), '')`).Scan(&dump)
	for _, bad := range []string{"secret filter", "ro-secret-pw", "select 42"} {
		if strings.Contains(dump, bad) {
			t.Fatalf("%q leaked into the database", bad)
		}
	}
}

func TestReplayNeverRunsAWriteTwice(t *testing.T) {
	e := newEnv(t, "admin")
	okShot(e)
	r, job := e.submit(contracts.DbRequestInput{Op: contracts.DbOpPgExec, SQL: "insert into t values (1)"}, e.user)
	if err := e.h.Write(context.Background(), job); err != nil {
		t.Fatal(err)
	}
	if e.row(r.id).Status != "done" || len(e.fake.OneShotCalls) != 1 {
		t.Fatal("first run")
	}
	// the queue runs the same job again (a retry): nothing happens
	if err := e.h.Write(context.Background(), job); err != nil || len(e.fake.OneShotCalls) != 1 {
		t.Fatalf("a finished request ran again: %v", err)
	}
	// a crash after the claim: the row is left running, then the reaper requeues the job
	r2, job2 := e.submit(contracts.DbRequestInput{Op: contracts.DbOpPgExec, SQL: "insert into t values (2)"}, e.user)
	if _, err := e.d.Q.ClaimDbRequest(context.Background(), r2.id); err != nil {
		t.Fatal(err)
	}
	if err := e.h.Write(context.Background(), job2); err != nil {
		t.Fatal(err)
	}
	row := e.row(r2.id)
	if row.Status != "failed" || row.ErrorCode.String != contracts.DbErrInterrupted || len(e.fake.OneShotCalls) != 1 {
		t.Fatalf("interrupted write: %+v, helper runs %d", row, len(e.fake.OneShotCalls))
	}
}

func TestEntryChecks(t *testing.T) {
	e := newEnv(t, "developer")
	okShot(e)
	other := testdb.User(t, e.pool, false)
	testdb.Member(t, e.pool, e.proj, other, "viewer")
	check := func(name string, in contracts.DbRequestInput, user uuid.UUID, mutate func(db.Job) db.Job, wantStatus, wantCode string) {
		t.Helper()
		before := len(e.fake.OneShotCalls)
		r, job := e.submit(in, user)
		if mutate != nil {
			job = mutate(job)
		}
		var err error
		if job.Type == "db_write" {
			err = e.h.Write(context.Background(), job)
		} else {
			err = e.h.Read(context.Background(), job)
		}
		if err != nil {
			t.Fatalf("%s: handler returned %v (a plain error would be retried)", name, err)
		}
		row := e.row(r.id)
		if row.Status != wantStatus || row.ErrorCode.String != wantCode {
			t.Fatalf("%s: status=%s code=%q, want %s %q", name, row.Status, row.ErrorCode.String, wantStatus, wantCode)
		}
		if len(e.fake.OneShotCalls) != before {
			t.Fatalf("%s: the helper ran", name)
		}
		if row.SealedInput != nil {
			t.Fatalf("%s: sealed input left behind", name)
		}
	}
	// mode mismatch: a write request submitted on a db_read job
	check("mode mismatch", contracts.DbRequestInput{Op: contracts.DbOpPgExec, SQL: "delete from t where id=1"}, e.user,
		func(j db.Job) db.Job { j.Type = "db_read"; return j }, "refused", contracts.DbErrRefused)
	// the job's requester is not the request's user
	check("user mismatch", query("select 1"), e.user,
		func(j db.Job) db.Job { j.RequestedBy = uuid.NullUUID{UUID: other, Valid: true}; return j }, "refused", contracts.DbErrForbidden)
	// project mismatch
	check("project mismatch", query("select 1"), e.user,
		func(j db.Job) db.Job { j.ProjectID = uuid.NullUUID{UUID: uuid.New(), Valid: true}; return j }, "refused", contracts.DbErrForbidden)
	// a viewer may not read the data; a developer may not write
	check("viewer reads", query("select 1"), other, nil, "refused", contracts.DbErrForbidden)
	check("developer writes", contracts.DbRequestInput{Op: contracts.DbOpPgExec, SQL: "insert into t values (1)"}, e.user, nil, "refused", contracts.DbErrForbidden)
	// removed from the project after queueing: the agent re-checks
	gone := testdb.User(t, e.pool, false)
	testdb.Member(t, e.pool, e.proj, gone, "developer")
	r, job := e.submit(query("select 1"), gone)
	_, _ = e.pool.Exec(context.Background(), `DELETE FROM memberships WHERE user_id=$1`, gone)
	_ = e.h.Read(context.Background(), job)
	if row := e.row(r.id); row.Status != "refused" || len(e.fake.OneShotCalls) != 0 {
		t.Fatalf("removed member: %+v", row)
	}
	// blocked, or off the allowlist, after queueing: refused, platform admins too
	for name, tc := range map[string]struct {
		admin bool
		take  func(uuid.UUID)
	}{
		"blocked":                  {false, func(u uuid.UUID) { testdb.Block(t, e.pool, u) }},
		"allow rule removed":       {false, func(u uuid.UUID) { testdb.DropAllow(t, e.pool, u) }},
		"blocked platform admin":   {true, func(u uuid.UUID) { testdb.Block(t, e.pool, u) }},
		"admin without allow rule": {true, func(u uuid.UUID) { testdb.DropAllow(t, e.pool, u) }},
	} {
		u := testdb.User(t, e.pool, tc.admin)
		testdb.Member(t, e.pool, e.proj, u, "developer")
		r, job := e.submit(query("select 1"), u)
		tc.take(u)
		if err := e.h.Read(context.Background(), job); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if row := e.row(r.id); row.Status != "refused" || row.ErrorCode.String != contracts.DbErrForbidden || len(e.fake.OneShotCalls) != 0 || row.SealedInput != nil {
			t.Fatalf("%s: %+v, helper runs %d", name, row, len(e.fake.OneShotCalls))
		}
	}
	// an allowed platform admin with no membership still runs
	adm := testdb.User(t, e.pool, true)
	ra, jobA := e.submit(query("select 1"), adm)
	if err := e.h.Read(context.Background(), jobA); err != nil {
		t.Fatal(err)
	}
	if row := e.row(ra.id); row.Status != "done" || len(e.fake.OneShotCalls) != 1 {
		t.Fatalf("allowed admin: %+v", row)
	}
	e.fake.OneShotCalls = nil
	// op that does not match the sealed input's op
	pub, _, _ := box.GenerateKey(rand.Reader)
	raw, _ := json.Marshal(contracts.DbRequestInput{Op: contracts.DbOpPgExec, SQL: "drop table t", ResultKey: base64.StdEncoding.EncodeToString(pub[:])})
	sealed, _ := secrets.Seal(e.keys.Public(), raw)
	rr, _ := e.d.Q.InsertDbRequest(context.Background(), db.InsertDbRequestParams{ProjectID: e.proj, DatabaseID: e.dbid,
		UserID: uuid.NullUUID{UUID: e.user, Valid: true}, Op: "pg.query", Mode: "read", SealedInput: sealed, KeyID: pgtype.Text{String: e.keys.KeyID, Valid: true}})
	payload, _ := json.Marshal(contracts.DbRequestPayload{RequestID: rr.ID.String()})
	_ = e.h.Read(context.Background(), db.Job{Type: "db_read", Payload: payload, ProjectID: uuid.NullUUID{UUID: e.proj, Valid: true}, RequestedBy: uuid.NullUUID{UUID: e.user, Valid: true}})
	if row := e.row(rr.ID); row.Status != "failed" || len(e.fake.OneShotCalls) != 0 {
		t.Fatalf("op swap: %+v", row)
	}
}

func TestWriteGuardsAndAudit(t *testing.T) {
	e := newEnv(t, "admin")
	okShot(e)
	run := func(in contracts.DbRequestInput) (db.DbRequest, req) {
		r, job := e.submit(in, e.user)
		if err := e.h.Write(context.Background(), job); err != nil {
			t.Fatal(err)
		}
		return e.row(r.id), r
	}
	// destructive without the typed name: refused, helper never runs
	row, r := run(contracts.DbRequestInput{Op: contracts.DbOpPgExec, SQL: "drop table secret_things"})
	if row.Status != "refused" || row.ErrorCode.String != contracts.DbErrNeedsConfirm || len(e.fake.OneShotCalls) != 0 {
		t.Fatalf("drop without confirm: %+v", row)
	}
	if b, ok := e.result(r, r.prv, r.pub); !ok || b.Error == nil {
		t.Fatal("the friendly refusal must be readable by the requester")
	}
	// wrong name, "simple" confirm, UPDATE without WHERE: all refused
	for _, in := range []contracts.DbRequestInput{
		{Op: contracts.DbOpPgExec, SQL: "drop table t", Confirm: "typed", TypedName: "other-name"},
		{Op: contracts.DbOpPgExec, SQL: "drop table t", Confirm: "simple"},
		{Op: contracts.DbOpPgExec, SQL: "update t set a = 1", Confirm: "simple"},
		{Op: contracts.DbOpPgExec, SQL: "insert into t values (1); drop table t", Confirm: "simple"},
	} {
		if row, _ := run(in); row.ErrorCode.String != contracts.DbErrNeedsConfirm {
			t.Fatalf("%q: %+v", in.SQL, row)
		}
	}
	if len(e.fake.OneShotCalls) != 0 {
		t.Fatal("helper ran for a refused write")
	}
	// plain INSERT and UPDATE with WHERE need no typed name, and need no REASSIGN
	for _, sql := range []string{"insert into t values (1)", "update t set a = 1 where id = 2", "delete from t where id = 3"} {
		if row, _ := run(contracts.DbRequestInput{Op: contracts.DbOpPgExec, SQL: sql, Confirm: "simple"}); row.Status != "done" {
			t.Fatalf("%q: %+v", sql, row)
		}
	}
	if len(e.admins) != 0 {
		t.Fatalf("REASSIGN OWNED ran for DML: %v", e.admins)
	}
	// typed DDL runs and is followed by REASSIGN OWNED
	row, _ = run(contracts.DbRequestInput{Op: contracts.DbOpPgExec, SQL: "create table made (a int)", Confirm: "typed", TypedName: e.slug})
	if row.Status != "done" || len(e.admins) != 1 || !strings.Contains(e.admins[0], "REASSIGN OWNED BY modulo_rw TO app") {
		t.Fatalf("ddl: %+v admins=%v", row, e.admins)
	}
	// the helper was told to use the write login
	var dq contracts.DbqRequest
	_ = json.Unmarshal(e.fake.OneShotCalls[len(e.fake.OneShotCalls)-1].Stdin, &dq)
	if dq.User != "modulo_rw" || dq.Mode != "write" || dq.Password != "rw-secret-pw" {
		t.Fatalf("%+v", dq)
	}
	// audit: one row per write that reached the helper or was refused, never SQL
	var n int
	var all string
	_ = e.pool.QueryRow(context.Background(), `SELECT count(*), coalesce(string_agg(metadata::text, ' '), '') FROM audit_log WHERE action='database.write'`).Scan(&n, &all)
	if n < 4 || strings.Contains(all, "secret_things") || strings.Contains(all, "insert into") || strings.Contains(all, "create table") {
		t.Fatalf("audit: %d rows: %s", n, all)
	}
	// guard
	_, _ = e.pool.Exec(context.Background(), `UPDATE databases SET read_only_guard = true WHERE id=$1`, e.dbid)
	before := len(e.fake.OneShotCalls)
	if row, _ := run(contracts.DbRequestInput{Op: contracts.DbOpPgExec, SQL: "insert into t values (9)"}); row.ErrorCode.String != contracts.DbErrReadOnlyGuard || len(e.fake.OneShotCalls) != before {
		t.Fatalf("guard: %+v", row)
	}
	// reads still work under the guard
	r3, job := e.submit(query("select 1"), e.user)
	_ = e.h.Read(context.Background(), job)
	if e.row(r3.id).Status != "done" {
		t.Fatal("read blocked by the guard")
	}
}

func TestNotConfigured(t *testing.T) {
	e := newEnv(t, "developer")
	e.d.Config.DBQImage = ""
	e.h = New(e.d)
	r, job := e.submit(query("select 1"), e.user)
	if err := e.h.Read(context.Background(), job); err != nil {
		t.Fatal(err)
	}
	if row := e.row(r.id); row.ErrorCode.String != "not_configured" || len(e.fake.OneShotCalls) != 0 {
		t.Fatalf("%+v", row)
	}
}

func TestHelperErrorsAreCodesOnly(t *testing.T) {
	e := newEnv(t, "developer")
	e.fake.OneShotFunc = func(dockerx.FakeOneShot) ([]byte, int, error) {
		return []byte(`{"t":"err","code":"sqlstate:42P01","error":{"sqlstate":"42P01","message":"relation \"hunter2_table\" does not exist"}}` + "\n"), 0, nil
	}
	r, job := e.submit(query("select * from hunter2_table"), e.user)
	if err := e.h.Read(context.Background(), job); err != nil {
		t.Fatal(err)
	}
	row := e.row(r.id)
	if row.Status != "failed" || row.ErrorCode.String != "sqlstate:42P01" {
		t.Fatalf("%+v", row)
	}
	body, ok := e.result(r, r.prv, r.pub)
	if !ok || body.Error == nil || !strings.Contains(body.Error.Message, "hunter2_table") {
		t.Fatal("the error text must be in the encrypted result")
	}
	var dump string
	_ = e.pool.QueryRow(context.Background(), `SELECT coalesce((SELECT string_agg(r::text,' ') FROM db_requests r),'') || coalesce((SELECT string_agg(j::text,' ') FROM jobs j),'')`).Scan(&dump)
	if strings.Contains(dump, "hunter2_table") {
		t.Fatal("database error text leaked into requests or jobs")
	}
}

func TestOneShotErrors(t *testing.T) {
	for _, c := range []struct {
		name  string
		err   error
		write bool
		code  string
		state string
	}{
		{"cap read", dockerx.ErrOneShotOutputCap, false, contracts.DbErrTooLarge, "failed"},
		{"deadline read", dockerx.ErrOneShotDeadline, false, contracts.DbErrTimeout, "failed"},
		{"deadline write", dockerx.ErrOneShotDeadline, true, contracts.DbErrInterrupted, "failed"},
		{"docker broke read", io.ErrUnexpectedEOF, false, codeInternal, "failed"},
		{"docker broke write", io.ErrUnexpectedEOF, true, contracts.DbErrInterrupted, "failed"},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newEnv(t, "admin")
			e.fake.OneShotFunc = func(dockerx.FakeOneShot) ([]byte, int, error) { return nil, 0, c.err }
			in := query("select 1")
			if c.write {
				in = contracts.DbRequestInput{Op: contracts.DbOpPgExec, SQL: "insert into t values (1)"}
			}
			r, job := e.submit(in, e.user)
			var err error
			if c.write {
				err = e.h.Write(context.Background(), job)
			} else {
				err = e.h.Read(context.Background(), job)
			}
			if err != nil {
				t.Fatalf("returned %v: the queue would retry", err)
			}
			row := e.row(r.id)
			if row.Status != c.state || row.ErrorCode.String != c.code {
				t.Fatalf("%+v", row)
			}
		})
	}
}

func TestBusyWhenTheDatabaseIsOccupied(t *testing.T) {
	e := newEnv(t, "developer")
	release := make(chan struct{})
	started := make(chan struct{}, 2)
	e.fake.OneShotFunc = func(dockerx.FakeOneShot) ([]byte, int, error) {
		started <- struct{}{}
		<-release
		return []byte(okLines), 0, nil
	}
	_, j1 := e.submit(query("select 1"), e.user)
	done := make(chan error, 1)
	go func() { done <- e.h.Read(context.Background(), j1) }()
	<-started
	r2, j2 := e.submit(query("select 2"), e.user)
	start := time.Now()
	if err := e.h.Read(context.Background(), j2); err != nil {
		t.Fatal(err)
	}
	if row := e.row(r2.id); row.ErrorCode.String != contracts.DbErrBusy || time.Since(start) > 3*time.Second {
		t.Fatalf("%+v after %s", row, time.Since(start))
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestCancelStopsTheHelper(t *testing.T) {
	e := newEnv(t, "developer")
	entered := make(chan struct{})
	e.d.Docker = nil
	e.fake.OneShotFunc = nil
	blocker := &blockingDocker{Fake: e.fake, entered: entered}
	e.d.Docker = blocker
	e.h = New(e.d)
	e.h.Poll = 50 * time.Millisecond
	e.h.Admin = nil
	r, job := e.submit(query("select pg_sleep(100)"), e.user)
	done := make(chan error, 1)
	go func() { done <- e.h.Read(context.Background(), job) }()
	<-entered
	if _, err := e.pool.Exec(context.Background(), `UPDATE db_requests SET cancel_requested = true WHERE id=$1`, r.id); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("cancel did not stop the helper")
	}
	if row := e.row(r.id); row.Status != "cancelled" {
		t.Fatalf("%+v", row)
	}
}

type blockingDocker struct {
	*dockerx.Fake
	entered chan struct{}
}

func (b *blockingDocker) RunOneShot(ctx context.Context, _ dockerx.ContainerSpec, _ []byte, _ int64, _ time.Duration) ([]byte, int, error) {
	close(b.entered)
	<-ctx.Done()
	return nil, 0, ctx.Err()
}

func TestSweeper(t *testing.T) {
	e := newEnv(t, "developer")
	ctx := context.Background()
	old, _ := e.submit(query("select 1"), e.user)
	fresh, _ := e.submit(query("select 2"), e.user)
	ancient, _ := e.submit(query("select 3"), e.user)
	_, err := e.pool.Exec(ctx, `UPDATE db_requests SET created_at = now() - interval '11 minutes' WHERE id=$1`, old.id)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = e.pool.Exec(ctx, `UPDATE db_requests SET created_at = now() - interval '31 days', status='done' WHERE id=$1`, ancient.id)
	for _, id := range []uuid.UUID{old.id, fresh.id} {
		_, _ = e.pool.Exec(ctx, `INSERT INTO db_results (request_id, sealed_body, expires_at) VALUES ($1, 'x', now() - interval '1 minute')`, id)
	}
	sctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { StartSweeper(sctx, e.d); close(done) }()
	time.Sleep(500 * time.Millisecond)
	cancel()
	<-done
	if e.row(old.id).SealedInput != nil {
		t.Fatal("an input older than 10 minutes survived")
	}
	if e.row(fresh.id).SealedInput == nil {
		t.Fatal("a fresh input was nulled")
	}
	var n int
	_ = e.pool.QueryRow(ctx, `SELECT count(*) FROM db_results`).Scan(&n)
	if n != 0 {
		t.Fatal("expired results survived")
	}
	if _, err := e.d.Q.GetDbRequest(ctx, ancient.id); err == nil {
		t.Fatal("metadata older than 30 days survived")
	}
}

func TestWriteCancelIsNeverReportedAsNotRun(t *testing.T) {
	e := newEnv(t, "admin")
	entered := make(chan struct{})
	e.d.Docker = &blockingDocker{Fake: e.fake, entered: entered}
	e.h = New(e.d)
	e.h.Poll = 50 * time.Millisecond
	r, job := e.submit(contracts.DbRequestInput{Op: contracts.DbOpPgExec, SQL: "update t set a = 1 where id > 0"}, e.user)
	done := make(chan error, 1)
	go func() { done <- e.h.Write(context.Background(), job) }()
	<-entered
	_, _ = e.pool.Exec(context.Background(), `UPDATE db_requests SET cancel_requested = true WHERE id=$1`, r.id)
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("cancel did not stop the helper")
	}
	if row := e.row(r.id); row.Status != "failed" || row.ErrorCode.String != contracts.DbErrInterrupted {
		t.Fatalf("%+v", row)
	}
}

// The panel waits on NOTIFY db_results for every ending, with or without a result.
func TestNotifyOnEveryEnding(t *testing.T) {
	e := newEnv(t, "developer")
	conn, err := e.pool.Acquire(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	if _, err := conn.Exec(context.Background(), "LISTEN db_results"); err != nil {
		t.Fatal(err)
	}
	okShot(e)
	for _, in := range []contracts.DbRequestInput{query("select 1"), {Op: contracts.DbOpPgExec, SQL: "insert into t values (1)"}} {
		r, job := e.submit(in, e.user) // the second is refused: a developer cannot write
		if in.Op.IsWrite() {
			_ = e.h.Write(context.Background(), job)
		} else {
			_ = e.h.Read(context.Background(), job)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		n, err := conn.Conn().WaitForNotification(ctx)
		cancel()
		if err != nil || n.Payload != r.id.String() {
			t.Fatalf("no notification for %s: %v", r.id, err)
		}
		if row := e.row(r.id); row.Status == "refused" && !row.ErrorCode.Valid {
			t.Fatal("a refused request must have an error code")
		}
	}
}
