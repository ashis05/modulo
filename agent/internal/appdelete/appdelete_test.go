package appdelete

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/agent/internal/deploy"
	"github.com/ashis05/modulo/agent/internal/dockerx"
	"github.com/ashis05/modulo/agent/internal/queue"
	"github.com/ashis05/modulo/agent/internal/retention"
	"github.com/ashis05/modulo/contracts"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

type fakeStore struct {
	app      *db.GetAppRow
	admin    bool
	gate     string // sign-in gate: "" allowed, "block", "none" (no rule)
	gateErr  error
	role     string
	hasRole  bool
	refs     []string
	depIDs   []uuid.UUID
	inflight int64
	audits   []db.InsertAuditParams
	cleared  bool
	deleted  int
	log      *[]string
}

func (s *fakeStore) rec(x string) { *s.log = append(*s.log, x) }

func (s *fakeStore) GetApp(context.Context, uuid.UUID) (db.GetAppRow, error) {
	if s.app == nil {
		return db.GetAppRow{}, pgx.ErrNoRows
	}
	return *s.app, nil
}
func (s *fakeStore) GetUserAccessKinds(context.Context, uuid.UUID) ([]string, error) {
	switch {
	case s.gateErr != nil:
		return nil, s.gateErr
	case s.gate == "block":
		return []string{"allow", "block"}, nil
	case s.gate == "none":
		return nil, nil
	}
	return []string{"allow"}, nil
}
func (s *fakeStore) IsPlatformAdmin(context.Context, uuid.UUID) (bool, error) { return s.admin, nil }
func (s *fakeStore) GetMembershipRole(context.Context, db.GetMembershipRoleParams) (db.GetMembershipRoleRow, error) {
	if !s.hasRole {
		return db.GetMembershipRoleRow{}, pgx.ErrNoRows
	}
	return db.GetMembershipRoleRow{Role: s.role}, nil
}
func (s *fakeStore) ListAppImageRefs(context.Context, uuid.UUID) ([]string, error) {
	return s.refs, nil
}
func (s *fakeStore) ListAppDeploymentIDs(context.Context, uuid.UUID) ([]uuid.UUID, error) {
	return s.depIDs, nil
}
func (s *fakeStore) CountInflightDeploymentsForProject(context.Context, db.CountInflightDeploymentsForProjectParams) (int64, error) {
	return s.inflight, nil
}
func (s *fakeStore) GetDeploymentWithApp(context.Context, uuid.UUID) (db.GetDeploymentWithAppRow, error) {
	return db.GetDeploymentWithAppRow{}, nil
}
func (s *fakeStore) ClearProjectSubnet(context.Context, uuid.UUID) error {
	s.rec("ClearProjectSubnet")
	s.cleared = true
	return nil
}
func (s *fakeStore) DeleteApp(context.Context, uuid.UUID) (int64, error) {
	s.rec("DeleteApp")
	s.deleted++
	s.app = nil
	return 1, nil
}
func (s *fakeStore) InsertAudit(_ context.Context, a db.InsertAuditParams) error {
	s.audits = append(s.audits, a)
	return nil
}

type fakeRegistry struct {
	tags    map[string]string // "repo:tag" -> digest
	deleted []string
	err     error
	log     *[]string
}

func (r *fakeRegistry) Lookup(_ context.Context, repo, tag string) (retention.Manifest, bool, error) {
	d, ok := r.tags[repo+":"+tag]
	return retention.Manifest{Digest: d}, ok, nil
}
func (r *fakeRegistry) DeleteManifest(_ context.Context, repo, digest string) error {
	if r.err != nil {
		return r.err
	}
	*r.log = append(*r.log, "DeleteManifest "+repo)
	r.deleted = append(r.deleted, repo+"@"+digest)
	for k, v := range r.tags {
		if strings.HasPrefix(k, repo+":") && v == digest {
			delete(r.tags, k)
		}
	}
	return nil
}

type nopLock struct{ locked, unlocked int }

func (l *nopLock) LockApp(context.Context, uuid.UUID) (func(), error) {
	l.locked++
	return func() { l.unlocked++ }, nil
}

type fixture struct {
	h     *Handler
	st    *fakeStore
	dk    *dockerx.Fake
	rt    *deploy.FakeRouter
	reg   *fakeRegistry
	lock  *nopLock
	job   db.Job
	proj  uuid.UUID
	steps []string
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	f := &fixture{proj: uuid.New()}
	app := db.GetAppRow{ID: uuid.New(), ProjectID: f.proj, Slug: "web", Status: "deleting"}
	user := uuid.New()
	f.st = &fakeStore{app: &app, hasRole: true, role: "admin", log: &f.steps,
		refs: []string{"registry:5000/proj/web:a", "registry:5000/proj/web:b"}}
	f.reg = &fakeRegistry{tags: map[string]string{"proj/web:a": "sha256:1", "proj/web:b": "sha256:2"}, log: &f.steps}
	f.dk = &dockerx.Fake{}
	f.rt = &deploy.FakeRouter{Routes: map[string]deploy.Route{"web": {AppSlug: "web"}}}
	f.lock = &nopLock{}
	f.h = &Handler{Store: f.st, Docker: f.dk, Router: f.rt, Registry: f.reg, Locker: f.lock,
		Traefik: "modulo-traefik-1", Domain: "platform.test", Log: slog.New(slog.DiscardHandler)}
	f.job = db.Job{ID: 1, Type: "delete_app", Payload: []byte(`{"app_id":"` + app.ID.String() + `"}`),
		RequestedBy: uuid.NullUUID{UUID: user, Valid: true}, ProjectID: uuid.NullUUID{UUID: f.proj, Valid: true}}

	ctx := context.Background()
	net := dockerx.NetworkName(f.proj.String())
	if _, err := f.dk.EnsureNetwork(ctx, dockerx.NetworkSpec{ProjectID: f.proj.String(), SubnetIndex: 3}); err != nil {
		t.Fatal(err)
	}
	if err := f.dk.ConnectNetwork(ctx, "modulo-traefik-1", net); err != nil {
		t.Fatal(err)
	}
	mk := func(name, slug string) {
		if _, err := f.dk.CreateAndStart(ctx, dockerx.ContainerSpec{Name: name, Network: net,
			Labels: map[string]string{contracts.LabelProject: f.proj.String(), contracts.LabelApp: slug}}); err != nil {
			t.Fatal(err)
		}
	}
	mk("modulo-web-aaaa", "web")
	mk("modulo-web-bbbb", "web")
	dep := uuid.New()
	f.st.depIDs = []uuid.UUID{dep}
	if _, err := f.dk.CreateAndStart(ctx, dockerx.ContainerSpec{Name: "modulo-probe-aaaa", Network: net,
		Labels: map[string]string{contracts.LabelProject: f.proj.String(), contracts.LabelDeployment: dep.String(), contracts.LabelProbe: "1"}}); err != nil {
		t.Fatal(err)
	}
	f.dk.Images["registry:5000/proj/web:a"] = true
	f.dk.Calls = nil
	return f
}

func (f *fixture) run(t *testing.T) error {
	t.Helper()
	return f.h.Handle(context.Background(), f.job)
}

func TestDeletesEverythingInOrder(t *testing.T) {
	f := newFixture(t)
	if err := f.run(t); err != nil {
		t.Fatal(err)
	}
	if len(f.rt.Routes) != 0 || f.rt.Calls[0] != "Remove web" {
		t.Fatalf("route not removed first: %v", f.rt.Calls)
	}
	if got := f.dk.RunningNames(); len(got) != 1 || got[0] != "modulo-traefik-1" {
		t.Fatalf("containers left: %v", got)
	}
	if len(f.dk.CallsTo("Remove")) != 3 { // two app containers and the probe
		t.Fatalf("calls: %v", f.dk.Calls)
	}
	if len(f.reg.deleted) != 2 || f.dk.Images["registry:5000/proj/web:a"] {
		t.Fatalf("images: %v %v", f.reg.deleted, f.dk.Images)
	}
	// Traefik leaves the network before the network goes.
	dis, rem := -1, -1
	for i, c := range f.dk.Calls {
		if strings.HasPrefix(c, "DisconnectNetwork modulo-traefik-1") {
			dis = i
		}
		if strings.HasPrefix(c, "RemoveNetwork") {
			rem = i
		}
	}
	if dis < 0 || rem < 0 || dis > rem {
		t.Fatalf("disconnect/remove order wrong: %v", f.dk.Calls)
	}
	// The row goes after the registry and the subnet, and an audit entry exists.
	want := []string{"DeleteManifest proj/web", "DeleteManifest proj/web", "ClearProjectSubnet", "DeleteApp"}
	if strings.Join(f.steps, ",") != strings.Join(want, ",") {
		t.Fatalf("steps %v, want %v", f.steps, want)
	}
	if len(f.st.audits) != 1 || f.st.audits[0].Action != "app.deleted" {
		t.Fatalf("audit: %v", f.st.audits)
	}
	if f.lock.locked != 1 || f.lock.unlocked != 1 {
		t.Fatalf("lock %d/%d", f.lock.locked, f.lock.unlocked)
	}
}

func TestSecondRunIsANoOp(t *testing.T) {
	f := newFixture(t)
	if err := f.run(t); err != nil {
		t.Fatal(err)
	}
	f.dk.Calls = nil
	f.rt.Calls = nil
	if err := f.run(t); err != nil {
		t.Fatalf("second run: %v", err)
	}
	if len(f.dk.Calls) != 0 || len(f.rt.Calls) != 0 || f.st.deleted != 1 {
		t.Fatalf("second run did work: %v %v", f.dk.Calls, f.rt.Calls)
	}
}

func TestMissingContainersAndRegistryTagsAreNotErrors(t *testing.T) {
	f := newFixture(t)
	f.dk.Containers = map[string]*dockerx.FakeContainer{}
	f.reg.tags = map[string]string{}
	if err := f.run(t); err != nil {
		t.Fatal(err)
	}
	if f.st.deleted != 1 {
		t.Fatal("row not deleted")
	}
}

func TestRegistryFailureKeepsTheRowForARetry(t *testing.T) {
	f := newFixture(t)
	f.reg.err = errors.New("registry down")
	if err := f.run(t); err == nil {
		t.Fatal("want an error")
	}
	if f.st.deleted != 0 || f.st.app == nil || f.st.app.Status != "deleting" || len(f.st.audits) != 0 {
		t.Fatal("the row must stay (status deleting) for a retry")
	}
	// The retry finishes the job.
	f.reg.err = nil
	if err := f.run(t); err != nil {
		t.Fatal(err)
	}
	if f.st.deleted != 1 {
		t.Fatal("retry did not delete")
	}
}

func TestKeepsNetworkWhileOtherAppsRun(t *testing.T) {
	f := newFixture(t)
	net := dockerx.NetworkName(f.proj.String())
	if _, err := f.dk.CreateAndStart(context.Background(), dockerx.ContainerSpec{Name: "modulo-other-cccc", Network: net,
		Labels: map[string]string{contracts.LabelProject: f.proj.String(), contracts.LabelApp: "other"}}); err != nil {
		t.Fatal(err)
	}
	if err := f.run(t); err != nil {
		t.Fatal(err)
	}
	if len(f.dk.CallsTo("RemoveNetwork")) != 0 || len(f.dk.CallsTo("DisconnectNetwork")) != 0 || f.st.cleared {
		t.Fatalf("network touched while another app runs: %v", f.dk.Calls)
	}
	if _, ok := f.dk.Containers["modulo-other-cccc"]; !ok {
		t.Fatal("another app's container was removed")
	}
	if f.st.deleted != 1 {
		t.Fatal("row not deleted")
	}
}

func TestKeepsNetworkWhileAnotherDeployIsQueued(t *testing.T) {
	f := newFixture(t)
	f.st.inflight = 1
	if err := f.run(t); err != nil {
		t.Fatal(err)
	}
	if len(f.dk.CallsTo("RemoveNetwork")) != 0 {
		t.Fatal("removed the network under a queued deploy")
	}
}

func TestRoleRecheck(t *testing.T) {
	cases := map[string]func(f *fixture){
		"developer":    func(f *fixture) { f.st.role = "developer" },
		"viewer":       func(f *fixture) { f.st.role = "viewer" },
		"not a member": func(f *fixture) { f.st.hasRole = false },
		"no requester": func(f *fixture) { f.job.RequestedBy = uuid.NullUUID{} },
		"wrong project": func(f *fixture) {
			f.job.ProjectID = uuid.NullUUID{UUID: uuid.New(), Valid: true}
		},
		"not marked deleting": func(f *fixture) { f.st.app.Status = "active" },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			mutate(f)
			err := f.run(t)
			if err == nil || !queue.IsPermanent(err) {
				t.Fatalf("want a permanent refusal, got %v", err)
			}
			if len(f.dk.Calls) != 0 || len(f.rt.Calls) != 0 || f.st.deleted != 0 {
				t.Fatal("work was done despite the refusal")
			}
		})
	}
	for name, mutate := range map[string]func(f *fixture){
		"blocked":                func(f *fixture) { f.st.gate = "block" },
		"allow rule removed":     func(f *fixture) { f.st.gate = "none" },
		"blocked platform admin": func(f *fixture) { f.st.gate, f.st.admin = "block", true },
		"admin without a rule":   func(f *fixture) { f.st.gate, f.st.admin = "none", true },
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			mutate(f)
			err := f.run(t)
			if err == nil || !queue.IsPermanent(err) {
				t.Fatalf("want a permanent refusal, got %v", err)
			}
			if len(f.dk.Calls) != 0 || len(f.rt.Calls) != 0 || f.st.deleted != 0 {
				t.Fatal("work was done despite the refusal")
			}
		})
	}
	t.Run("gate query error is an error, not a pass", func(t *testing.T) {
		f := newFixture(t)
		f.st.gateErr = errors.New("db down")
		err := f.run(t)
		if err == nil || queue.IsPermanent(err) {
			t.Fatalf("want a retryable error, got %v", err)
		}
		if len(f.dk.Calls) != 0 || f.st.deleted != 0 {
			t.Fatal("work was done despite the failed check")
		}
	})
	t.Run("platform admin without membership", func(t *testing.T) {
		f := newFixture(t)
		f.st.hasRole, f.st.admin = false, true
		if err := f.run(t); err != nil {
			t.Fatal(err)
		}
	})
}

// Delete removes every container labelled for the app, and no other app's.
func TestRemoveContainersTakesOnlyTheAppsOwn(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	net := dockerx.NetworkName(f.proj.String())
	for name, labels := range map[string]map[string]string{
		"modulo-web-cccc": {"modulo.project": f.proj.String(), "modulo.app": "web"},
		"modulo-web-dddd": {"modulo.project": f.proj.String(), "modulo.app": "web"},
		"modulo-web-eeee": contracts.Labels(f.proj.String(), "web", ""),
		"modulo-api-1":    contracts.Labels(f.proj.String(), "api", ""),
	} {
		if _, err := f.dk.CreateAndStart(ctx, dockerx.ContainerSpec{Name: name, Network: net, Labels: labels}); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.h.removeContainers(ctx, map[string]string{contracts.LabelApp: "web"}, slog.New(slog.DiscardHandler)); err != nil {
		t.Fatal(err)
	}
	for _, gone := range []string{"modulo-web-aaaa", "modulo-web-cccc", "modulo-web-dddd", "modulo-web-eeee"} {
		if _, ok := f.dk.Containers[gone]; ok {
			t.Errorf("%s should be removed", gone)
		}
	}
	if _, ok := f.dk.Containers["modulo-api-1"]; !ok {
		t.Error("another app's container must stay")
	}
}
