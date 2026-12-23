//go:build integration

package changeapply

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"

	"github.com/ashis05/modulo/agent/internal/configplan"
	"github.com/ashis05/modulo/agent/internal/dbmgr"
	"github.com/ashis05/modulo/agent/internal/moduloyml"
	"github.com/google/uuid"
)

const (
	pushSha1 = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	pushSha2 = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

// fakeFiles serves modulo.yml by commit. onRead runs inside ReadFile (a test can
// change the world while the agent reads the file).
type fakeFiles struct {
	mu     sync.Mutex
	files  map[string]string
	reads  int
	err    error // returned by ReadFile when set
	onRead func()
}

func (ff *fakeFiles) set(commit, yaml string) {
	ff.mu.Lock()
	defer ff.mu.Unlock()
	if ff.files == nil {
		ff.files = map[string]string{}
	}
	ff.files[commit] = yaml
}

func (ff *fakeFiles) ReadFile(_ context.Context, _ int64, _, commit string) (File, error) {
	ff.mu.Lock()
	y, ok := ff.files[commit]
	ff.reads++
	hook, rerr := ff.onRead, ff.err
	ff.mu.Unlock()
	if rerr != nil {
		return File{}, rerr
	}
	if hook != nil {
		hook()
	}
	if !ok {
		return File{Missing: true}, nil
	}
	pf, problems := moduloyml.ParseFile(strings.NewReader(y), dbmgr.YmlOffered(), "modulo.yml")
	if len(problems) > 0 {
		var ps []string
		for _, p := range problems {
			ps = append(ps, p.String())
		}
		return File{Problems: ps}, nil
	}
	if pf.V2 != nil {
		return File{Spec: pf.V2}, nil
	}
	return File{Version1: true}, nil
}

// connect connects repo 10, branch main, to the project and returns the source id.
func (f *fix) connect() uuid.UUID {
	f.t.Helper()
	if f.files == nil {
		f.files = &fakeFiles{}
		f.svc.Files = f.files
	}
	f.exec(`DELETE FROM apps WHERE id = $1`, f.app) // the fixture's own app would be built too
	var id uuid.UUID
	if err := f.pool.QueryRow(context.Background(),
		`INSERT INTO config_sources (project_id, repo_id, branch, connected_by) VALUES ($1, 10, 'main', $2) RETURNING id`, f.proj, f.admin).Scan(&id); err != nil {
		f.t.Fatal(err)
	}
	f.source = id
	return id
}

type pushOpts struct {
	commit   string
	yaml     string // "" for none (not connected, or file missing)
	direct   bool   // an admin's own push: requested_by is the decider
	removals map[string]string
	promoted bool // requested_by is the approver, but through the panel (a removals key)
}

// pushRequest records an applying push request the way the sync does: plan built
// from the file and the state now, decided by the admin.
func (f *fix) pushRequest(o pushOpts) (uuid.UUID, string) {
	f.t.Helper()
	if o.commit == "" {
		o.commit = pushSha1
	}
	ctx := context.Background()
	if f.files == nil {
		f.files = &fakeFiles{}
		f.svc.Files = f.files
	}
	var spec *moduloyml.SpecV2
	if f.source != uuid.Nil && o.yaml != "" {
		f.files.set(o.commit, o.yaml)
		file, _ := f.files.ReadFile(ctx, 10, "main", o.commit)
		if file.Spec == nil {
			f.t.Fatalf("test yaml is not version 2: %v", file.Problems)
		}
		spec = file.Spec
	}
	st, err := configplan.LoadState(ctx, f.svc.q, f.proj, 10, "main", f.source)
	if err != nil {
		f.t.Fatal(err)
	}
	plan := configplan.Build(spec, st)
	hash := plan.Hash(o.commit)
	requester := f.dev
	if o.direct {
		requester = f.admin
	}
	// The panel's approve always writes a removals key; the sync's own insert leaves {}.
	input := map[string]any{}
	if !o.direct {
		rem := o.removals
		if rem == nil {
			rem = map[string]string{}
		}
		input["removals"] = rem
	}
	if o.promoted { // a member promoted to admin who approves their own request
		requester = f.admin
	}
	ib, _ := json.Marshal(input)
	var src any
	if f.source != uuid.Nil {
		src = f.source
	}
	var id uuid.UUID
	if err := f.pool.QueryRow(ctx, `
INSERT INTO change_requests (project_id, kind, status, repo_id, branch, config_source_id, commit_sha, commit_message,
                             requested_by, pusher_login, plan, plan_hash, decided_by, decided_at, decision_input)
VALUES ($1, 'push', 'applying', 10, 'main', $2, $3, 'a message', $4, 'pusher', $5::jsonb, $6, $7, now(), $8::jsonb) RETURNING id`,
		f.proj, src, o.commit, requester, string(plan.JSON()), hash, f.admin, string(ib)).Scan(&id); err != nil {
		f.t.Fatal(err)
	}
	return id, hash
}

// applyReq runs the job for a request as the admin.
func (f *fix) applyReq(id uuid.UUID, hash string) error {
	return f.svc.Handle(context.Background(), f.job(id, hash, f.admin))
}

func (f *fix) appField(slug, col string) string {
	f.t.Helper()
	var v string
	if err := f.pool.QueryRow(context.Background(), fmt.Sprintf(`SELECT coalesce(%s::text, '<null>') FROM apps WHERE slug = $1`, col), slug).Scan(&v); err != nil {
		f.t.Fatalf("%s.%s: %v", slug, col, err)
	}
	return v
}

func (f *fix) snapshot() string {
	f.t.Helper()
	var s string
	for _, q := range []string{
		`SELECT coalesce(string_agg(slug || ':' || status || ':' || coalesce(config_source_id::text, '') || ':' || managed_fields::text, ',' ORDER BY slug), '') FROM apps`,
		`SELECT coalesce(string_agg(slug || ':' || status, ',' ORDER BY slug), '') FROM databases`,
		`SELECT count(*)::text FROM database_links`,
		`SELECT count(*)::text FROM builds`,
		`SELECT count(*)::text FROM jobs`,
		`SELECT count(*)::text FROM audit_log`,
	} {
		var part string
		if err := f.pool.QueryRow(context.Background(), q).Scan(&part); err != nil {
			f.t.Fatal(err)
		}
		s += part + "|"
	}
	return s
}
