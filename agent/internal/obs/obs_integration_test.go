//go:build integration

package obs

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/ashis05/modulo/agent/internal/config"
	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/agent/internal/deps"
	"github.com/ashis05/modulo/agent/internal/queue"
	"github.com/ashis05/modulo/agent/internal/testdb"
	"github.com/ashis05/modulo/contracts"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
)

type fixture struct {
	d       deps.Deps
	project uuid.UUID
	app     uuid.UUID
	dbID    uuid.UUID
	user    uuid.UUID
}

func setup(t *testing.T, cfg config.Config) fixture {
	t.Helper()
	pool, _ := testdb.New(t)
	ctx := context.Background()
	f := fixture{
		d: deps.Deps{Pool: pool, Q: db.New(pool), Config: cfg, Log: slog.New(slog.NewTextHandler(io.Discard, nil))},
	}
	f.project = testdb.Project(t, pool, "p-one")
	f.user = testdb.User(t, pool, false)
	testdb.Member(t, pool, f.project, f.user, "viewer")
	testdb.Installation(t, pool, 1, 1, "acme/a")
	f.app = testdb.App(t, pool, f.project, "app-one", 1, "main")
	if err := pool.QueryRow(ctx, `INSERT INTO databases (project_id, slug, kind, version, memory_mb, cpu_millis, disk_quota_mb)
		VALUES ($1, 'db-one', 'postgres', '17', 256, 500, 512) RETURNING id`, f.project).Scan(&f.dbID); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f fixture) request(t *testing.T, kind string, app bool) uuid.UUID {
	t.Helper()
	p := db.InsertObsRequestParams{ProjectID: f.project, UserID: uuid.NullUUID{UUID: f.user, Valid: true}, Kind: kind, SealedInput: []byte{1}, KeyID: pgtype.Text{String: "k", Valid: true}}
	if app {
		p.AppID = uuid.NullUUID{UUID: f.app, Valid: true}
	} else {
		p.DatabaseID = uuid.NullUUID{UUID: f.dbID, Valid: true}
	}
	r, err := f.d.Q.InsertObsRequest(context.Background(), p)
	if err != nil {
		t.Fatal(err)
	}
	return r.ID
}

func jobFor(id uuid.UUID, typ string) db.Job {
	b, _ := json.Marshal(contracts.ObsRequestPayload{RequestID: id.String()})
	return db.Job{ID: 42, Type: typ, Payload: b}
}

// An unimplemented obs job fails cleanly: the request ends failed with a fixed
// code, the job fails once with no retry, and nothing is read from the input.
func TestStubFailsCleanly(t *testing.T) {
	for _, tc := range []struct {
		name string
		cfg  config.Config
		code string
	}{
		{"unconfigured", config.Config{}, contracts.ObsErrNotConfigured},
		{"configured", config.Config{LokiURL: "http://loki:3100"}, contracts.ObsErrNotImplemented},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := setup(t, tc.cfg)
			for _, kind := range []contracts.ObsKind{contracts.ObsKindLogs, contracts.ObsKindMetrics, contracts.ObsKindTail} {
				for _, app := range []bool{true, false} {
					id := f.request(t, string(kind), app)
					err := NotImplemented(f.d, kind.JobType())(context.Background(), jobFor(id, string(kind.JobType())))
					if err == nil || !queue.IsPermanent(err) {
						t.Fatalf("%s: want a permanent error, got %v", kind, err)
					}
					row, err := f.d.Q.GetObsRequest(context.Background(), id)
					if err != nil {
						t.Fatal(err)
					}
					if row.Status != "failed" || row.ErrorCode.String != tc.code || row.SealedInput != nil {
						t.Fatalf("%s: status %q code %q input kept %v", kind, row.Status, row.ErrorCode.String, row.SealedInput != nil)
					}
				}
			}
		})
	}
	// A payload that is not ours never panics.
	f := setup(t, config.Config{})
	if err := NotImplemented(f.d, contracts.JobLogsQuery)(context.Background(), db.Job{ID: 1, Payload: []byte("{not json")}); err == nil {
		t.Fatal("want an error")
	}
}

func TestQueriesRoundTrip(t *testing.T) {
	f := setup(t, config.Config{})
	ctx := context.Background()
	q := f.d.Q

	id := f.request(t, "logs", true)
	if _, err := q.ClaimObsRequest(ctx, id); err != nil {
		t.Fatal(err)
	}
	if _, err := q.ClaimObsRequest(ctx, id); err == nil {
		t.Fatal("a request is claimed once")
	}
	if err := q.InsertObsResult(ctx, db.InsertObsResultParams{RequestID: id, Seq: 0, SealedBody: []byte{9}, TtlSeconds: 120}); err != nil {
		t.Fatal(err)
	}
	// Same (request, seq) again is ignored, a new seq is a new batch.
	if err := q.InsertObsResult(ctx, db.InsertObsResultParams{RequestID: id, Seq: 0, SealedBody: []byte{8}, TtlSeconds: 120}); err != nil {
		t.Fatal(err)
	}
	if err := q.InsertObsResult(ctx, db.InsertObsResultParams{RequestID: id, Seq: 1, SealedBody: []byte{7}, TtlSeconds: 1}); err != nil {
		t.Fatal(err)
	}
	if n, err := q.FinishObsRequest(ctx, db.FinishObsRequestParams{ID: id, Status: "done", RowCount: pgtype.Int4{Int32: 3, Valid: true}}); err != nil || n != 1 {
		t.Fatalf("finish: %d %v", n, err)
	}
	if n, _ := q.FinishObsRequest(ctx, db.FinishObsRequestParams{ID: id, Status: "failed"}); n != 0 {
		t.Fatal("a finished request cannot be finished again")
	}
	time.Sleep(1200 * time.Millisecond)
	if err := q.PurgeObs(ctx); err != nil {
		t.Fatal(err)
	}
	if n := testdb.Count(t, f.d.Pool, "SELECT 1 FROM obs_results WHERE request_id = '"+id.String()+"'"); n != 1 {
		t.Fatalf("only the unexpired batch should remain, got %d", n)
	}

	// Crash facts: an app's and a database's stay apart, and are listed newest first.
	for i, c := range []struct {
		app  bool
		kind string
	}{{true, "exit"}, {true, "oom"}, {false, "exit"}} {
		p := db.InsertRuntimeEventParams{ProjectID: f.project, ContainerName: "modulo-x-12345678", Kind: c.kind, OccurredAt: time.Now().Add(time.Duration(i) * time.Second), OomKilled: c.kind == "oom"}
		if c.app {
			p.AppID = uuid.NullUUID{UUID: f.app, Valid: true}
		} else {
			p.DatabaseID = uuid.NullUUID{UUID: f.dbID, Valid: true}
		}
		if _, err := q.InsertRuntimeEvent(ctx, p); err != nil {
			t.Fatal(err)
		}
	}
	apps, err := q.ListRuntimeEvents(ctx, db.ListRuntimeEventsParams{AppID: uuid.NullUUID{UUID: f.app, Valid: true}})
	if err != nil || len(apps) != 2 || apps[0].Kind != "oom" {
		t.Fatalf("app events: %v %v", apps, err)
	}
	dbs, err := q.ListRuntimeEvents(ctx, db.ListRuntimeEventsParams{DatabaseID: uuid.NullUUID{UUID: f.dbID, Valid: true}})
	if err != nil || len(dbs) != 1 {
		t.Fatalf("database events: %v %v", dbs, err)
	}

	// The database's container name is "in use" for any app selector.
	row, err := q.GetObsDatabaseTarget(ctx, db.GetObsDatabaseTargetParams{ID: f.dbID, ProjectID: f.project})
	if err != nil {
		t.Fatal(err)
	}
	used, err := q.ContainerNameInUse(ctx, db.ContainerNameInUseParams{Name: row.ContainerName.String, ExceptAppID: f.app})
	if err != nil || !used.Bool {
		t.Fatalf("a database container name must be flagged: %v %v", used, err)
	}
	free, err := q.ContainerNameInUse(ctx, db.ContainerNameInUseParams{Name: "modulo-app-one-deadbeef", ExceptAppID: f.app})
	if err != nil || free.Bool {
		t.Fatalf("an unused name must not be flagged: %v %v", free, err)
	}
	if _, err := q.GetObsDatabaseTarget(ctx, db.GetObsDatabaseTargetParams{ID: f.dbID, ProjectID: uuid.New()}); err == nil {
		t.Fatal("a database of another project must not resolve")
	}

	// Platform stats: one row, upserted.
	for i := 0; i < 2; i++ {
		if err := q.UpsertPlatformStats(ctx, db.UpsertPlatformStatsParams{DiskTotalBytes: pgtype.Int8{Int64: 100, Valid: true}, SourceErrors: []string{"prom_down"}}); err != nil {
			t.Fatal(err)
		}
	}
	if n := testdb.Count(t, f.d.Pool, "SELECT 1 FROM platform_stats"); n != 1 {
		t.Fatalf("platform_stats rows: %d", n)
	}

	// Tail counts.
	if _, err := q.InsertObsRequest(ctx, db.InsertObsRequestParams{ProjectID: f.project, AppID: uuid.NullUUID{UUID: f.app, Valid: true}, UserID: uuid.NullUUID{UUID: f.user, Valid: true}, Kind: "tail"}); err != nil {
		t.Fatal(err)
	}
	c, err := q.CountOpenObsTails(ctx, db.CountOpenObsTailsParams{UserID: uuid.NullUUID{UUID: f.user, Valid: true}, AppID: uuid.NullUUID{UUID: f.app, Valid: true}})
	if err != nil || c.ForUser != 1 || c.ForTarget != 1 || c.Total != 1 {
		t.Fatalf("tail counts: %+v %v", c, err)
	}
}
