//go:build integration

package dbbrowser

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"

	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/agent/internal/dockerx"
	"github.com/ashis05/modulo/agent/internal/migreader"
	"github.com/ashis05/modulo/agent/internal/secrets"
	"github.com/ashis05/modulo/agent/internal/testdb"
	"github.com/ashis05/modulo/contracts"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
	"golang.org/x/crypto/nacl/box"
)

// migEnv adds an app linked to the env's database.
func migEnv(t *testing.T, role string) (*env, uuid.UUID) {
	e := newEnv(t, role)
	testdb.Installation(t, e.pool, 7001, 7002, "acme/web")
	app := testdb.App(t, e.pool, e.proj, "web", 7002, "main")
	_, err := e.pool.Exec(context.Background(),
		`INSERT INTO database_links (database_id, app_id, project_id, env_key) VALUES ($1,$2,$3,'DATABASE_URL')`, e.dbid, app, e.proj)
	if err != nil {
		t.Fatal(err)
	}
	return e, app
}

// migShot answers like the helper: discovery finds schema_migrations, which holds two versions.
func migShot(e *env, seen *[]string) {
	line := func(rows ...[]string) []byte {
		var b strings.Builder
		b.WriteString(`{"t":"head","columns":[]}` + "\n")
		for _, r := range rows {
			cells := make([]contracts.DbCell, len(r))
			for i := range r {
				if r[i] != "\x00" {
					v := r[i]
					cells[i].V = &v
				}
			}
			j, _ := json.Marshal(contracts.DbqLine{T: "row", Cells: cells})
			b.Write(j)
			b.WriteString("\n")
		}
		b.WriteString(`{"t":"foot","ms":3}` + "\n")
		return []byte(b.String())
	}
	e.fake.OneShotFunc = func(c dockerx.FakeOneShot) ([]byte, int, error) {
		var dq contracts.DbqRequest
		if err := json.Unmarshal(c.Stdin, &dq); err != nil {
			return nil, 1, err
		}
		*seen = append(*seen, dq.Input.SQL)
		if dq.Input.Op != contracts.DbOpPgQuery || dq.DeadlineMS != 5000 || dq.Mode != "read" || dq.User != "modulo_ro" {
			return nil, 1, context.Canceled
		}
		if dq.Input.SQL == migreader.DiscoverSQL {
			return line([]string{"public", "schema_migrations"}), 0, nil
		}
		return line([]string{"20240502000000", "\x00", "\x00"}, []string{"20240501000000", "\x00", "\x00"}), 0, nil
	}
}

func (e *env) submitMig(in contracts.DbRequestInput, user uuid.UUID, jobType string) (req, db.Job) {
	pub, prv, _ := box.GenerateKey(rand.Reader)
	in.ResultKey = base64.StdEncoding.EncodeToString(pub[:])
	raw, _ := json.Marshal(in)
	sealed, err := secrets.Seal(e.keys.Public(), raw)
	if err != nil {
		e.t.Fatal(err)
	}
	r, err := e.d.Q.InsertDbRequest(context.Background(), db.InsertDbRequestParams{
		ProjectID: e.proj, DatabaseID: e.dbid, UserID: uuid.NullUUID{UUID: user, Valid: true},
		Op: string(in.Op), Mode: "read", SealedInput: sealed, KeyID: pgtype.Text{String: e.keys.KeyID, Valid: true},
	})
	if err != nil {
		e.t.Fatal(err)
	}
	payload, _ := json.Marshal(contracts.DbRequestPayload{RequestID: r.ID.String()})
	var job db.Job
	err = e.pool.QueryRow(context.Background(),
		`INSERT INTO jobs (type, payload, project_id, requested_by) VALUES ($1,$2,$3,$4) RETURNING id, type, payload, project_id, requested_by`,
		jobType, payload, e.proj, user).Scan(&job.ID, &job.Type, &job.Payload, &job.ProjectID, &job.RequestedBy)
	if err != nil {
		e.t.Fatal(err)
	}
	return req{id: r.ID, pub: pub, prv: prv}, job
}

func migReq(app uuid.UUID) contracts.DbRequestInput {
	return contracts.DbRequestInput{Op: contracts.DbOpMigrationsRead, App: app.String()}
}

func TestMigrationsDeveloperIsServed(t *testing.T) {
	e, app := migEnv(t, "developer")
	var seen []string
	migShot(e, &seen)
	r, job := e.submitMig(migReq(app), e.user, "migrations_read")
	if err := e.h.Migrations(context.Background(), job); err != nil {
		t.Fatal(err)
	}
	row := e.row(r.id)
	if row.Status != "done" || row.SealedInput != nil {
		t.Fatalf("row: %+v", row)
	}
	body, ok := e.result(r, r.prv, r.pub)
	if !ok || body.Migrations == nil || !body.Migrations.Recognized || len(body.Migrations.Migrations) != 2 ||
		body.Migrations.Migrations[0].Tool != "rails" || body.Migrations.Migrations[0].Name != "20240502000000" {
		t.Fatalf("result: %+v", body)
	}
	if len(seen) != 2 || seen[0] != migreader.DiscoverSQL {
		t.Fatalf("statements: %v", seen)
	}
	for _, c := range e.fake.OneShotCalls {
		if p := dockerx.HelperHardeningProblems(c.Spec); len(p) != 0 {
			t.Fatalf("%v", p)
		}
	}
}

func TestMigrationsRefusals(t *testing.T) {
	e, app := migEnv(t, "developer")
	var seen []string
	migShot(e, &seen)
	viewer := testdb.User(t, e.pool, false)
	testdb.Member(t, e.pool, e.proj, viewer, "viewer")
	blocked := testdb.User(t, e.pool, false)
	testdb.Member(t, e.pool, e.proj, blocked, "developer")
	testdb.Block(t, e.pool, blocked)
	// An app of the same project that is not linked to the database.
	testdb.Installation(t, e.pool, 7003, 7004, "acme/other")
	unlinked := testdb.App(t, e.pool, e.proj, "other", 7004, "main")
	// An app of another project.
	p2 := testdb.Project(t, e.pool, "proj-"+uuid.NewString()[:8])
	testdb.Installation(t, e.pool, 7005, 7006, "acme/third")
	foreign := testdb.App(t, e.pool, p2, "third", 7006, "main")

	check := func(name string, in contracts.DbRequestInput, user uuid.UUID, jobType, wantStatus, wantCode string) {
		t.Helper()
		before := len(seen)
		r, job := e.submitMig(in, user, jobType)
		var err error
		if jobType == "migrations_read" {
			err = e.h.Migrations(context.Background(), job)
		} else {
			err = e.h.Read(context.Background(), job)
		}
		if err != nil {
			t.Fatalf("%s: handler returned %v", name, err)
		}
		row := e.row(r.id)
		if row.Status != wantStatus || row.ErrorCode.String != wantCode {
			t.Fatalf("%s: status %q code %q, want %q %q", name, row.Status, row.ErrorCode.String, wantStatus, wantCode)
		}
		if len(seen) != before {
			t.Fatalf("%s: the helper ran", name)
		}
		if body, ok := e.result(r, r.prv, r.pub); ok && body.Migrations != nil {
			t.Fatalf("%s: a result was delivered", name)
		}
	}
	check("viewer", migReq(app), viewer, "migrations_read", "refused", "forbidden")
	check("blocked user", migReq(app), blocked, "migrations_read", "refused", "forbidden")
	check("app not linked", migReq(unlinked), e.user, "migrations_read", "refused", "forbidden")
	check("app of another project", migReq(foreign), e.user, "migrations_read", "refused", "forbidden")
	check("no app", contracts.DbRequestInput{Op: contracts.DbOpMigrationsRead}, e.user, "migrations_read", "failed", "bad_request")
	check("migrations op on a db_read job", migReq(app), e.user, "db_read", "refused", "refused")
	check("another op on a migrations_read job", query("select 1"), e.user, "migrations_read", "refused", "refused")
	// the requester must be the job's requester
	r, job := e.submitMig(migReq(app), e.user, "migrations_read")
	job.RequestedBy = uuid.NullUUID{UUID: viewer, Valid: true}
	if err := e.h.Migrations(context.Background(), job); err != nil {
		t.Fatal(err)
	}
	if row := e.row(r.id); row.Status != "refused" || len(seen) != 0 {
		t.Fatalf("mismatched requester: %+v", row)
	}
}
