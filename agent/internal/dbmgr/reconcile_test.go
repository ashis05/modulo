package dbmgr

import (
	"context"
	"io"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/agent/internal/dockerx"
	"github.com/ashis05/modulo/contracts"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

// memStore is an in-memory many-row store for reconcile and usage.
type memStore struct {
	mu     sync.Mutex
	rows   map[uuid.UUID]*db.Database
	audits []db.InsertAuditParams
	jobs   []db.InsertJobForDatabaseIfNoneParams
	// last is the newest job per "type|database id".
	last map[string]db.LatestDatabaseJobRow
	// usage records SetDatabaseUsage calls.
	usage []db.SetDatabaseUsageParams
}

func newMemStore(rows ...db.Database) *memStore {
	m := &memStore{rows: map[uuid.UUID]*db.Database{}, last: map[string]db.LatestDatabaseJobRow{}}
	for i := range rows {
		r := rows[i]
		m.rows[r.ID] = &r
	}
	return m
}

func (m *memStore) list(statuses ...string) []db.Database {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []db.Database
	for _, r := range m.rows {
		for _, s := range statuses {
			if r.Status == s {
				out = append(out, *r)
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID.String() < out[j].ID.String() })
	return out
}

func (m *memStore) ListDatabasesForReconcile(context.Context) ([]db.Database, error) {
	return m.list("ready", "error"), nil
}
func (m *memStore) ListOpenDatabases(context.Context) ([]db.Database, error) {
	return m.list("creating", "restarting", "deleting", "renaming"), nil
}
func (m *memStore) GetDatabase(_ context.Context, id uuid.UUID) (db.Database, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if r, ok := m.rows[id]; ok {
		return *r, nil
	}
	return db.Database{}, pgx.ErrNoRows
}
func (m *memStore) SetDatabaseHealth(_ context.Context, a db.SetDatabaseHealthParams) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.rows[a.ID].Health = pgtype.Text{String: a.Health, Valid: true}
	return 1, nil
}
func (m *memStore) SetDatabaseUsage(_ context.Context, a db.SetDatabaseUsageParams) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r := m.rows[a.ID]
	r.VolumeBytes, r.OverQuota, r.ReadOnlyGuard = a.VolumeBytes, a.OverQuota, a.ReadOnlyGuard
	m.usage = append(m.usage, a)
	return 1, nil
}
func (m *memStore) TransitionDatabaseStatus(_ context.Context, a db.TransitionDatabaseStatusParams) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r := m.rows[a.ID]
	for _, f := range a.FromStatuses {
		if r.Status == f {
			r.Status, r.Error = a.ToStatus, a.Error
			return 1, nil
		}
	}
	return 0, nil
}
func (m *memStore) ClearDatabaseRotationMarker(_ context.Context, a db.ClearDatabaseRotationMarkerParams) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r := m.rows[a.ID]
	if r.Error.Valid && r.Error.String == a.Marker {
		r.Error = pgtype.Text{}
		return 1, nil
	}
	return 0, nil
}
func (m *memStore) InsertAudit(_ context.Context, a db.InsertAuditParams) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.audits = append(m.audits, a)
	return nil
}
func (m *memStore) LatestDatabaseJob(_ context.Context, a db.LatestDatabaseJobParams) (db.LatestDatabaseJobRow, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if j, ok := m.last[a.Type+"|"+a.DatabaseID]; ok {
		return j, nil
	}
	return db.LatestDatabaseJobRow{}, pgx.ErrNoRows
}
func (m *memStore) InsertJobForDatabaseIfNone(_ context.Context, a db.InsertJobForDatabaseIfNoneParams) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.jobs = append(m.jobs, a)
	return int64(len(m.jobs)), nil
}

func (m *memStore) row(id uuid.UUID) db.Database {
	m.mu.Lock()
	defer m.mu.Unlock()
	return *m.rows[id]
}
func (m *memStore) auditActions() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []string
	for _, a := range m.audits {
		out = append(out, a.Action)
	}
	return out
}

// reconFixture is a created, ready database over a Fake Docker, plus a
// reconciler that looks at it through a memStore.
type reconFixture struct {
	*fixture
	ms *memStore
	r  *reconciler
}

func newReconFixture(t *testing.T, kind, version string) *reconFixture {
	t.Helper()
	f := newFixture(t, kind, version)
	if err := f.svc.HandleCreate(context.Background(), f.job(contracts.JobDatabaseCreate)); err != nil {
		t.Fatal(err)
	}
	f.requireStatus("ready")
	row := f.st.snapshot()
	ms := newMemStore(row)
	r := &reconciler{Service: f.svc, rs: ms, now: time.Now}
	f.svc.Log = slog.New(slog.NewTextHandler(io.Discard, nil))
	return &reconFixture{fixture: f, ms: ms, r: r}
}

func (rf *reconFixture) id() uuid.UUID { return rf.row.ID }
func (rf *reconFixture) run() error    { return rf.r.Run(context.Background()) }

func TestReconcileRunningContainerOnlyUpdatesHealth(t *testing.T) {
	rf := newReconFixture(t, "postgres", "17")
	before := len(rf.dk.CallsTo("CreateAndStart"))
	rf.dk.Health = map[string]string{rf.row.ContainerName.String: "unhealthy"}
	if err := rf.run(); err != nil {
		t.Fatal(err)
	}
	if got := rf.ms.row(rf.id()).Health.String; got != "unhealthy" {
		t.Fatalf("health %q", got)
	}
	if len(rf.dk.CallsTo("CreateAndStart")) != before || len(rf.dk.CallsTo("StartContainer")) != 0 {
		t.Fatal("a running container must be left alone")
	}
}

func TestReconcileStartsAStoppedContainer(t *testing.T) {
	rf := newReconFixture(t, "postgres", "17")
	rf.dk.Containers[rf.row.ContainerName.String].Running = false
	if err := rf.run(); err != nil {
		t.Fatal(err)
	}
	if !rf.dk.Containers[rf.row.ContainerName.String].Running {
		t.Fatal("the container was not started")
	}
	if got := rf.ms.row(rf.id()).Health.String; got != "starting" {
		t.Fatalf("health %q", got)
	}
	if rf.ms.row(rf.id()).Status != "ready" {
		t.Fatal("status changed")
	}
}

func TestReconcileRecreatesMissingContainerOnItsVolume(t *testing.T) {
	rf := newReconFixture(t, "postgres", "17")
	name, vol := rf.row.ContainerName.String, rf.row.VolumeName.String
	delete(rf.dk.Containers, name) // killed and removed
	if err := rf.run(); err != nil {
		t.Fatal(err)
	}
	c := rf.dk.Containers[name]
	if c == nil || !c.Running {
		t.Fatal("the container was not recreated")
	}
	if len(c.Spec.Mounts) != 1 || c.Spec.Mounts[0].Source != vol {
		t.Fatalf("not recreated on the existing volume: %+v", c.Spec.Mounts)
	}
	if _, ok := rf.dk.Volumes[vol]; !ok || len(rf.dk.VolumesRemovedByRemove) != 0 {
		t.Fatal("the volume must survive")
	}
	if got := rf.ms.row(rf.id()); got.Status != "ready" || got.Health.String != "healthy" {
		t.Fatalf("row %s/%s", got.Status, got.Health.String)
	}
	if a := rf.ms.auditActions(); len(a) != 1 || a[0] != "database.recreated" {
		t.Fatalf("audits %v", a)
	}
	rf.assertNoSecretInArgvOrEnv()
}

func TestReconcileNeverRecreatesWithoutItsVolume(t *testing.T) {
	rf := newReconFixture(t, "postgres", "17")
	name, vol := rf.row.ContainerName.String, rf.row.VolumeName.String
	delete(rf.dk.Containers, name)
	delete(rf.dk.Volumes, vol)
	created := len(rf.dk.CallsTo("CreateAndStart"))
	for i := 0; i < 2; i++ { // twice: the second pass must not repeat the audit row
		if err := rf.run(); err != nil {
			t.Fatal(err)
		}
	}
	if len(rf.dk.CallsTo("CreateAndStart")) != created || len(rf.dk.CallsTo("EnsureVolume")) != 1 {
		t.Fatal("created something over a missing volume")
	}
	got := rf.ms.row(rf.id())
	if got.Status != "error" || got.Error.String != VolumeMissingMessage || got.Health.String != "missing" {
		t.Fatalf("row %s / %q / %s", got.Status, got.Error.String, got.Health.String)
	}
	if a := rf.ms.auditActions(); len(a) != 1 || a[0] != "database.volume_missing" {
		t.Fatalf("audits %v", a)
	}
}

func TestReconcileRecoversWhenTheVolumeComesBack(t *testing.T) {
	rf := newReconFixture(t, "postgres", "17")
	name, vol := rf.row.ContainerName.String, rf.row.VolumeName.String
	labels := rf.dk.Volumes[vol].Labels
	delete(rf.dk.Containers, name)
	delete(rf.dk.Volumes, vol)
	if err := rf.run(); err != nil {
		t.Fatal(err)
	}
	rf.dk.Volumes[vol] = dockerx.FakeVolume{Labels: labels} // an admin restored it
	if err := rf.run(); err != nil {
		t.Fatal(err)
	}
	if got := rf.ms.row(rf.id()); got.Status != "ready" || got.Error.Valid {
		t.Fatalf("row %s %q", got.Status, got.Error.String)
	}
	if !rf.dk.Containers[name].Running {
		t.Fatal("not running")
	}
}

func TestReconcileSkipsARowThatWasNeverFullyCreated(t *testing.T) {
	rf := newReconFixture(t, "postgres", "17")
	rf.ms.rows[rf.id()].SealedPassword = nil
	delete(rf.dk.Containers, rf.row.ContainerName.String)
	if err := rf.run(); err != nil {
		t.Fatal(err)
	}
	if len(rf.dk.CallsTo("CreateAndStart")) != 1 {
		t.Fatal("reconcile must leave a half-created row to database_create")
	}
}

func TestReconcileUnhealthyRecreateIsAnErrorRow(t *testing.T) {
	rf := newReconFixture(t, "postgres", "17")
	name := rf.row.ContainerName.String
	delete(rf.dk.Containers, name)
	rf.dk.Health = map[string]string{name: "unhealthy"}
	if err := rf.run(); err != nil {
		t.Fatal(err)
	}
	got := rf.ms.row(rf.id())
	if got.Status != "error" || got.Health.String != "unhealthy" || !strings.Contains(got.Error.String, "did not become healthy") {
		t.Fatalf("row %s / %s / %q", got.Status, got.Health.String, got.Error.String)
	}
}

func TestReconcileOnlyReportsOrphansAndDeletesNothing(t *testing.T) {
	rf := newReconFixture(t, "postgres", "17")
	ghost := uuid.NewString()
	rf.dk.Containers["modulo-db-ghost"] = &dockerx.FakeContainer{
		ID: "x", Running: true, Networks: map[string]bool{},
		Spec: dockerx.ContainerSpec{Name: "modulo-db-ghost", Labels: map[string]string{contracts.LabelDatabase: ghost}},
	}
	rf.dk.Volumes["modulo-dbdata-ghost"] = dockerx.FakeVolume{Labels: map[string]string{contracts.LabelDatabase: ghost}}
	if err := rf.run(); err != nil {
		t.Fatal(err)
	}
	o := rf.r.Orphans
	if len(o.Containers) != 1 || o.Containers[0] != "modulo-db-ghost" || len(o.Volumes) != 1 || o.Volumes[0] != "modulo-dbdata-ghost" {
		t.Fatalf("orphans %+v", o)
	}
	if _, ok := rf.dk.Containers["modulo-db-ghost"]; !ok {
		t.Fatal("an orphan container was removed")
	}
	if _, ok := rf.dk.Volumes["modulo-dbdata-ghost"]; !ok {
		t.Fatal("an orphan volume was removed")
	}
	for _, m := range []string{"Remove", "RemoveKeepVolumes", "RemoveVolume", "RemoveNetwork"} {
		if len(rf.dk.CallsTo(m)) > 0 && m != "RemoveKeepVolumes" {
			t.Fatalf("reconcile called %s", m)
		}
	}
	// The real database is not an orphan.
	if len(o.Containers) != 1 {
		t.Fatal("the database's own container was reported")
	}
}

func TestReconcileRequeuesAStuckJob(t *testing.T) {
	rf := newReconFixture(t, "postgres", "17")
	row := rf.ms.row(rf.id())
	user := uuid.New()
	mk := func(status string, age time.Duration) db.Database {
		r := row
		r.ID, r.Status, r.UpdatedAt = uuid.New(), status, time.Now().Add(-age)
		r.CreatedBy = uuid.NullUUID{UUID: user, Valid: true}
		return r
	}
	stuckCreate, fresh, running, restart, deleting := mk("creating", time.Hour), mk("creating", time.Minute), mk("creating", time.Hour), mk("restarting", time.Hour), mk("deleting", time.Hour)
	other := uuid.New()
	rf.ms.rows[stuckCreate.ID], rf.ms.rows[fresh.ID], rf.ms.rows[running.ID], rf.ms.rows[restart.ID], rf.ms.rows[deleting.ID] = &stuckCreate, &fresh, &running, &restart, &deleting
	rf.ms.last["database_create|"+running.ID.String()] = db.LatestDatabaseJobRow{ID: 1, Status: "running"}
	rf.ms.last["database_restart|"+restart.ID.String()] = db.LatestDatabaseJobRow{ID: 2, Status: "done", RequestedBy: uuid.NullUUID{UUID: other, Valid: true}}
	// deleting has no earlier job and no requester to repeat: it is left alone.
	if err := rf.r.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	got := map[string]uuid.UUID{}
	for _, j := range rf.ms.jobs {
		got[j.Type+"|"+string(j.Payload)] = j.RequestedBy.UUID
	}
	if len(rf.ms.jobs) != 2 {
		t.Fatalf("queued %d jobs: %+v", len(rf.ms.jobs), rf.ms.jobs)
	}
	if got[`database_create|{"database_id":"`+stuckCreate.ID.String()+`"}`] != user {
		t.Fatalf("the stuck create was not requeued by its creator: %v", got)
	}
	if got[`database_restart|{"database_id":"`+restart.ID.String()+`"}`] != other {
		t.Fatalf("the stuck restart was not requeued by its requester: %v", got)
	}
}

// A rename that an agent restart stranded is queued again, with the admin
// who queued it; without an earlier job there is nobody to run it as.
func TestReconcileRequeuesAStrandedRename(t *testing.T) {
	rf := newReconFixture(t, "postgres", "17")
	row := rf.ms.row(rf.id())
	admin, other := uuid.New(), uuid.New()
	mk := func(age time.Duration) db.Database {
		r := row
		r.ID, r.Status, r.UpdatedAt = uuid.New(), "renaming", time.Now().Add(-age)
		return r
	}
	stranded, fresh, noJob := mk(time.Hour), mk(time.Minute), mk(time.Hour)
	rf.ms.rows[stranded.ID], rf.ms.rows[fresh.ID], rf.ms.rows[noJob.ID] = &stranded, &fresh, &noJob
	rf.ms.last["database_rename|"+stranded.ID.String()] = db.LatestDatabaseJobRow{ID: 1, Status: "failed", RequestedBy: uuid.NullUUID{UUID: admin, Valid: true}}
	rf.ms.last["database_rename|"+fresh.ID.String()] = db.LatestDatabaseJobRow{ID: 2, Status: "failed", RequestedBy: uuid.NullUUID{UUID: other, Valid: true}}
	if err := rf.r.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(rf.ms.jobs) != 1 || rf.ms.jobs[0].Type != "database_rename" || rf.ms.jobs[0].RequestedBy.UUID != admin ||
		string(rf.ms.jobs[0].Payload) != `{"database_id":"`+stranded.ID.String()+`"}` {
		t.Fatalf("queued %+v", rf.ms.jobs)
	}
}

func TestReconcileFinishesAnInterruptedRotation(t *testing.T) {
	rf := newReconFixture(t, "postgres", "17")
	row := rf.ms.row(rf.id())
	// Seal a new password with the marker, as HandleRotate's first step does.
	newPw, _, _ := rf.seals.SealOwn([]byte("brand-new-password-0123456789abcdef"))
	rf.ms.rows[rf.id()].SealedPassword = newPw
	rf.ms.rows[rf.id()].Error = pgtype.Text{String: RotationMarker, Valid: true}
	rf.rd.targets = []RedeployTarget{{AppID: uuid.New(), ProjectID: row.ProjectID}, {AppID: uuid.New(), ProjectID: row.ProjectID}}
	rf.dk.ExecCalls = nil
	if err := rf.run(); err != nil {
		t.Fatal(err)
	}
	if got := rf.ms.row(rf.id()); got.Error.Valid {
		t.Fatalf("the marker is still set: %q", got.Error.String)
	}
	applied := false
	for _, e := range rf.dk.ExecCalls {
		if strings.Contains(e.Stdin, "ALTER ROLE app PASSWORD 'brand-new-password-0123456789abcdef'") {
			applied = true
		}
		for _, c := range e.Cmd {
			if strings.Contains(c, "brand-new") {
				t.Fatal("the password is in an exec argv")
			}
		}
	}
	if !applied {
		t.Fatal("the new password was not applied")
	}
	if len(rf.rd.queued) != 2 {
		t.Fatalf("queued %d redeploys, want 2", len(rf.rd.queued))
	}
	for _, by := range rf.rd.by {
		if by != uuid.Nil {
			t.Fatal("reconcile has no requester")
		}
	}
	if a := rf.ms.auditActions(); len(a) != 1 || a[0] != "database.password_rotated" {
		t.Fatalf("audits %v", a)
	}
	// A second pass has nothing to do and queues nothing more.
	rf.dk.ExecCalls = nil
	if err := rf.run(); err != nil || len(rf.rd.queued) != 2 || len(rf.dk.ExecCalls) != 0 {
		t.Fatalf("second pass: %v queued=%d execs=%d", err, len(rf.rd.queued), len(rf.dk.ExecCalls))
	}
}

func TestReconcileRotationWithAStoppedContainerStartsItFirst(t *testing.T) {
	rf := newReconFixture(t, "postgres", "17")
	rf.dk.Containers[rf.row.ContainerName.String].Running = false
	rf.ms.rows[rf.id()].Error = pgtype.Text{String: RotationMarker, Valid: true}
	if err := rf.run(); err != nil {
		t.Fatal(err)
	}
	if !rf.dk.Containers[rf.row.ContainerName.String].Running || rf.ms.row(rf.id()).Error.Valid {
		t.Fatal("the container was not started and the rotation finished")
	}
}

func TestReconcileLeavesDatabaseContainersToThemselves(t *testing.T) {
	// The deploy reconcile lists modulo.app containers only; a database container
	// carries no such label, so it can never be touched by it.
	rf := newReconFixture(t, "postgres", "17")
	cs, err := rf.dk.ListByLabel(context.Background(), map[string]string{contracts.LabelApp: ""})
	if err != nil || len(cs) != 0 {
		t.Fatalf("a database container shows up as an app container: %v %v", cs, err)
	}
	spec := rf.dk.Containers[rf.row.ContainerName.String].Spec
	if _, has := spec.Labels[contracts.LabelApp]; has {
		t.Fatal("database container carries modulo.app")
	}
	if _, has := spec.Labels[contracts.LabelDeployment]; has {
		t.Fatal("database container carries modulo.deployment")
	}
}
