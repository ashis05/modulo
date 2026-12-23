//go:build integration

package cratemgr

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/ashis05/modulo/agent/internal/changeapply"
	"github.com/ashis05/modulo/agent/internal/configplan"
	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/agent/internal/dbmgr"
	"github.com/ashis05/modulo/agent/internal/deps"
	"github.com/ashis05/modulo/agent/internal/moduloyml"
	"github.com/ashis05/modulo/contracts"
	"github.com/google/uuid"
	"github.com/minio/minio-go/v7"
)

// End to end: an admin's push (change_apply writes the rows and queues the
// jobs) and then the crate jobs against the dev Garage, with and without a requester.

const (
	ymlSha = "dddddddddddddddddddddddddddddddddddddddd"
	ymlOne = "version: 2\napps:\n  web:\n    crates: [uploads]\ncrates:\n  uploads:\n    quota_mb: 100\n    env_prefix: FILES_\n"
)

type ymlFiles map[string]string

func (f ymlFiles) ReadFile(_ context.Context, _ int64, _, commit string) (changeapply.File, error) {
	y, ok := f[commit]
	if !ok {
		return changeapply.File{Missing: true}, nil
	}
	pf, problems := moduloyml.ParseFile(strings.NewReader(y), dbmgr.YmlOffered(), "modulo.yml")
	if len(problems) > 0 {
		return changeapply.File{Problems: []string{problems[0].String()}}, nil
	}
	return changeapply.File{Spec: pf.V2}, nil
}

// pushAsAdmin records an admin's own push (decided by them) of yaml and applies it.
func (e *env) pushAsAdmin(files ymlFiles, source uuid.UUID, commit string) {
	e.t.Helper()
	ctx := context.Background()
	pf, ps := moduloyml.ParseFile(strings.NewReader(files[commit]), dbmgr.YmlOffered(), "modulo.yml")
	if len(ps) > 0 || pf.V2 == nil {
		e.t.Fatalf("test file: %v", ps)
	}
	st, err := configplan.LoadState(ctx, e.q, e.project, 10, "main", source)
	if err != nil {
		e.t.Fatal(err)
	}
	plan := configplan.Build(pf.V2, st)
	if plan.HasProblem() {
		e.t.Fatalf("plan problems: %v", plan.Problems())
	}
	hash := plan.Hash(commit)
	var req uuid.UUID
	if err := e.pool.QueryRow(ctx, `
INSERT INTO change_requests (project_id, kind, status, repo_id, branch, config_source_id, commit_sha, requested_by, pusher_login,
                             plan, plan_hash, decided_by, decided_at, decision_input)
VALUES ($1, 'push', 'applying', 10, 'main', $2, $3, $4, 'admin', $5::jsonb, $6, $4, now(), '{}'::jsonb) RETURNING id`,
		e.project, source, commit, e.adm, string(plan.JSON()), hash).Scan(&req); err != nil {
		e.t.Fatal(err)
	}
	payload, _ := json.Marshal(contracts.ChangeApplyPayload{RequestID: req.String(), PlanHash: hash})
	svc := changeapply.New(deps.Deps{Pool: e.pool, Q: e.q, Log: e.svc.log()})
	svc.Files = files
	job := db.Job{ID: 1, Type: string(contracts.JobChangeApply), Payload: payload,
		ProjectID:   uuid.NullUUID{UUID: e.project, Valid: true},
		RequestedBy: uuid.NullUUID{UUID: e.adm, Valid: true}}
	if err := svc.Handle(ctx, job); err != nil {
		e.t.Fatalf("change_apply: %v", err)
	}
	var status, why string
	if err := e.pool.QueryRow(ctx, `SELECT status, coalesce(error, '') FROM change_requests WHERE id = $1`, req).Scan(&status, &why); err != nil || status != "applied" {
		e.t.Fatalf("request %s %q %v", status, why, err)
	}
}

// ymlJobs runs the queued crate_create and crate_link jobs in queue order, the way the
// worker would. withRequester false hands the handler a job with no requester.
func (e *env) ymlJobs(withRequester bool) int {
	e.t.Helper()
	ctx := context.Background()
	rows, err := e.pool.Query(ctx, `SELECT id, type, payload, requested_by FROM jobs WHERE type IN ('crate_create', 'crate_link') AND status = 'queued' ORDER BY id`)
	if err != nil {
		e.t.Fatal(err)
	}
	defer rows.Close()
	type j struct {
		id  int64
		typ string
		pl  []byte
		by  uuid.NullUUID
	}
	var jobs []j
	for rows.Next() {
		var x j
		if err := rows.Scan(&x.id, &x.typ, &x.pl, &x.by); err != nil {
			e.t.Fatal(err)
		}
		jobs = append(jobs, x)
	}
	rows.Close()
	for _, x := range jobs {
		job := db.Job{ID: x.id, Type: x.typ, Payload: x.pl, CreatedAt: time.Now(), ProjectID: uuid.NullUUID{UUID: e.project, Valid: true}}
		if withRequester {
			job.RequestedBy = x.by
		}
		if err := e.svc.Handlers(contracts.JobType(x.typ))(ctx, job); err != nil {
			e.t.Fatalf("%s: %v", x.typ, err)
		}
		if _, err := e.pool.Exec(ctx, `UPDATE jobs SET status = 'succeeded' WHERE id = $1`, x.id); err != nil {
			e.t.Fatal(err)
		}
	}
	return len(jobs)
}

func (e *env) connectYml() uuid.UUID {
	e.t.Helper()
	var id uuid.UUID
	if _, err := e.pool.Exec(context.Background(), `DELETE FROM apps WHERE id = $1`, e.app); err != nil {
		e.t.Fatal(err)
	}
	if err := e.pool.QueryRow(context.Background(),
		`INSERT INTO config_sources (project_id, repo_id, branch, connected_by) VALUES ($1, 10, 'main', $2) RETURNING id`, e.project, e.adm).Scan(&id); err != nil {
		e.t.Fatal(err)
	}
	return id
}

func TestAdminPushCreatesAndLinksACrateThatWorks(t *testing.T) {
	{
		const withRequester = true
		t.Run("jobs with the approver", func(t *testing.T) {
			e := newEnv(t)
			ctx := context.Background()
			src := e.connectYml()
			e.pushAsAdmin(ymlFiles{ymlSha: ymlOne}, src, ymlSha)
			if n := e.ymlJobs(withRequester); n != 2 {
				t.Fatalf("ran %d jobs", n)
			}
			var crate db.Bucket
			var link db.BucketLink
			rows, _ := e.q.ListBucketsForReconcile(ctx)
			if len(rows) != 1 {
				t.Fatalf("%d crates", len(rows))
			}
			crate = rows[0]
			if crate.Status != "ready" || crate.CreatedVia != "modulo_yml" || crate.QuotaMb != 100 || !crate.SourceAppID.Valid {
				t.Fatalf("crate %+v", crate)
			}
			links, _ := e.q.ListBucketLinksForBucket(ctx, crate.ID)
			if len(links) != 1 {
				t.Fatalf("%d links", len(links))
			}
			link = links[0]
			if link.Status != "ready" || link.EnvPrefix != "FILES_" {
				t.Fatalf("link %+v", link)
			}
			// The link key works on the crate, and the deploy overlay hands the app the six names.
			c := e.client(link.GarageKeyID.String, e.linkSecret(link))
			if err := e.put(c, crate.S3Name.String, "from-yml.txt", 99); err != nil {
				t.Fatalf("the yml link cannot write: %v", err)
			}
			if _, err := c.StatObject(ctx, crate.S3Name.String, "from-yml.txt", minio.StatObjectOptions{}); err != nil {
				t.Fatal(err)
			}
			appID := e.appID("web")
			env, secretVals, err := overlay(ctx, e.q, e.svc.Sealer, e.svc.log(), time.Millisecond, time.Second, appID)
			if err != nil {
				t.Fatal(err)
			}
			for _, n := range contracts.CrateEnvNames("FILES_") {
				if env[n] == "" {
					t.Fatalf("overlay lacks %s: %v", n, env)
				}
			}
			if env["FILES_BUCKET"] != crate.S3Name.String || len(secretVals) == 0 {
				t.Fatalf("overlay %v", env)
			}
			e.noSecretsInLogs()

			// Removing the key from the file keeps the data, the crate and the link; no job runs.
			const gone = "version: 2\napps:\n  web: {}\n"
			sha2 := "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"
			e.pushAsAdmin(ymlFiles{sha2: gone}, src, sha2)
			if n := e.ymlJobs(withRequester); n != 0 {
				t.Fatalf("removal queued %d crate jobs", n)
			}
			if got := e.getCrate(crate.ID); got.Status != "ready" {
				t.Fatalf("crate %s", got.Status)
			}
			if got := e.getLink(link.ID); got.Status != "ready" {
				t.Fatalf("link %s", got.Status)
			}
			if _, err := c.StatObject(ctx, crate.S3Name.String, "from-yml.txt", minio.StatObjectOptions{}); err != nil {
				t.Fatalf("the data or the key is gone: %v", err)
			}
		})
	}
}

func (e *env) appID(slug string) uuid.UUID {
	e.t.Helper()
	var id uuid.UUID
	if err := e.pool.QueryRow(context.Background(), `SELECT id FROM apps WHERE project_id = $1 AND slug = $2`, e.project, slug).Scan(&id); err != nil {
		e.t.Fatal(err)
	}
	return id
}

// The file never changes a crate that exists: a different quota or prefix is a note, and
// the crate's quota in the row (and in Garage) stays the panel's.
func TestQuotaInTheFileDoesNotOverrideThePanelValue(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	src := e.connectYml()
	made := e.mustCreate("uploads", 300) // the panel's crate, 300 MB
	files := ymlFiles{ymlSha: "version: 2\napps:\n  web:\n    crates: [uploads]\ncrates:\n  uploads:\n    quota_mb: 100\n    env_prefix: FILES_\n"}
	e.pushAsAdmin(files, src, ymlSha)
	if n := e.ymlJobs(true); n != 1 { // the link only; the crate already exists
		t.Fatalf("ran %d jobs", n)
	}
	if got := e.getCrate(made.ID); got.QuotaMb != 300 || got.CreatedVia != "panel" {
		t.Fatalf("crate %+v", got)
	}
	gb, err := e.admin.GetBucketByAlias(ctx, made.S3Name.String)
	if err != nil {
		t.Fatal(err)
	}
	if want := int64(300) << 20; gb.MaxSize == nil || *gb.MaxSize != want {
		t.Fatalf("garage quota %v", gb.MaxSize)
	}
	links, _ := e.q.ListBucketLinksForBucket(ctx, made.ID)
	if len(links) != 1 || links[0].Status != "ready" || links[0].EnvPrefix != "FILES_" {
		t.Fatalf("links %+v", links)
	}
}

// A crate_create or crate_link job with no requester is refused, even for a modulo.yml crate.
func TestYmlJobsWithNoRequesterAreRefused(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	src := e.connectYml()
	e.pushAsAdmin(ymlFiles{ymlSha: ymlOne}, src, ymlSha)
	rows, err := e.pool.Query(ctx, `SELECT id, type, payload FROM jobs WHERE type IN ('crate_create', 'crate_link') AND status = 'queued' ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	var jobs []db.Job
	for rows.Next() {
		j := db.Job{CreatedAt: time.Now(), ProjectID: uuid.NullUUID{UUID: e.project, Valid: true}}
		if err := rows.Scan(&j.ID, &j.Type, &j.Payload); err != nil {
			t.Fatal(err)
		}
		jobs = append(jobs, j)
	}
	rows.Close()
	if len(jobs) == 0 {
		t.Fatal("no jobs queued")
	}
	for _, j := range jobs {
		err := e.svc.Handlers(contracts.JobType(j.Type))(ctx, j)
		if err == nil || !strings.Contains(err.Error(), "not_allowed") {
			t.Fatalf("%s with no requester: %v", j.Type, err)
		}
	}
	if rows, _ := e.q.ListBucketsForReconcile(ctx); len(rows) != 1 || rows[0].Status == "ready" {
		t.Fatalf("the crate was made anyway: %+v", rows)
	}
}
