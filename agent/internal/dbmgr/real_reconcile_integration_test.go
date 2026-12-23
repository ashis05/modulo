//go:build integration

package dbmgr

import (
	"context"
	"io"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ashis05/modulo/contracts"
	"github.com/google/uuid"
)

// Reconcile and usage against the real daemon and the real dockerx client.
// Subnets 180 to 189; everything is named test-hj-*.

type realRecon struct {
	*fixture
	cd *realDocker
	ms *memStore
	r  *reconciler
}

func newRealRecon(t *testing.T, kind, version string, subnet int) *realRecon {
	t.Helper()
	f, cd := realFixture(t, kind, version, subnet)
	ctx := context.Background()
	if err := f.svc.HandleCreate(ctx, f.job(contracts.JobDatabaseCreate)); err != nil {
		t.Fatal(err)
	}
	f.requireStatus("ready")
	f.svc.Log = slog.New(slog.NewTextHandler(io.Discard, nil))
	ms := newMemStore(f.st.snapshot())
	return &realRecon{fixture: f, cd: cd, ms: ms, r: &reconciler{Service: f.svc, rs: ms, now: time.Now}}
}

func (rr *realRecon) id() uuid.UUID { return rr.row.ID }

func (rr *realRecon) waitHealthy(t *testing.T) {
	t.Helper()
	if err := rr.svc.waitHealthy(context.Background(), rr.row.ContainerName.String); err != nil {
		t.Fatal(err)
	}
}

// seed writes a row into the app's own database and returns a reader for it.
func (rr *realRecon) seed(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	c, err := pgConnect(ctx, containerIP(t, rr.cd, rr.fixture), "app", rr.pw(0))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close(ctx)
	mustExec(t, c, "CREATE TABLE IF NOT EXISTS keep (v text)")
	mustExec(t, c, "INSERT INTO keep VALUES ('precious')")
}

func (rr *realRecon) requireSeeded(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	c, err := pgConnect(ctx, containerIP(t, rr.cd, rr.fixture), "app", rr.pw(0))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close(ctx)
	var v string
	if err := c.QueryRow(ctx, "SELECT v FROM keep").Scan(&v); err != nil || v != "precious" {
		t.Fatalf("the data is gone: %q %v", v, err)
	}
}

func TestRealReconcileContainerKilled(t *testing.T) {
	rr := newRealRecon(t, "postgres", "17", 180)
	ctx := context.Background()
	rr.seed(t)
	name := rr.row.ContainerName.String
	if _, err := rr.cd.must(ctx, "kill", name); err != nil {
		t.Fatal(err)
	}
	// unless-stopped restarts a killed container on its own only after a daemon
	// restart; stop it for good so reconcile has something to do.
	if _, err := rr.cd.must(ctx, "update", "--restart=no", name); err != nil {
		t.Fatal(err)
	}
	if st, _ := rr.cd.InspectState(ctx, name); st.Running {
		t.Fatal("still running")
	}
	if err := rr.r.Run(ctx); err != nil {
		t.Fatal(err)
	}
	if st, _ := rr.cd.InspectState(ctx, name); !st.Running {
		t.Fatal("reconcile did not start the killed container")
	}
	if got := rr.ms.row(rr.id()); got.Health.String != "starting" || got.Status != "ready" {
		t.Fatalf("row %s / %s", got.Status, got.Health.String)
	}
	rr.waitHealthy(t)
	rr.requireSeeded(t)
	// A healthy database is only measured on the next pass.
	if err := rr.r.Run(ctx); err != nil {
		t.Fatal(err)
	}
	if got := rr.ms.row(rr.id()).Health.String; got != "healthy" {
		t.Fatalf("health %q", got)
	}
}

func TestRealReconcileContainerRemoved(t *testing.T) {
	rr := newRealRecon(t, "postgres", "17", 181)
	ctx := context.Background()
	rr.seed(t)
	name := rr.row.ContainerName.String
	if _, err := rr.cd.must(ctx, "rm", "-f", name); err != nil { // no -v: the volume stays
		t.Fatal(err)
	}
	if err := rr.r.Run(ctx); err != nil {
		t.Fatal(err)
	}
	if st, _ := rr.cd.InspectState(ctx, name); !st.Running || st.Health != "healthy" {
		t.Fatalf("not recreated and healthy: %+v", st)
	}
	if got := rr.ms.row(rr.id()); got.Status != "ready" || got.Health.String != "healthy" {
		t.Fatalf("row %s / %s", got.Status, got.Health.String)
	}
	rr.requireSeeded(t) // the same data, the same app password
	if a := rr.ms.auditActions(); len(a) != 1 || a[0] != "database.recreated" {
		t.Fatalf("audits %v", a)
	}
}

func TestRealReconcileVolumeMissingRefusesToBuildAnEmptyDatabase(t *testing.T) {
	rr := newRealRecon(t, "postgres", "17", 182)
	ctx := context.Background()
	name, vol := rr.row.ContainerName.String, rr.row.VolumeName.String
	if _, err := rr.cd.must(ctx, "rm", "-f", "-v", name); err != nil {
		t.Fatal(err)
	}
	if _, err := rr.cd.must(ctx, "volume", "rm", "-f", vol); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if err := rr.r.Run(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if st, _ := rr.cd.InspectState(ctx, name); st.Exists {
		t.Fatal("a container was created over a missing volume")
	}
	if ok, _ := rr.cd.VolumeExists(ctx, vol); ok {
		t.Fatal("a volume was created")
	}
	got := rr.ms.row(rr.id())
	if got.Status != "error" || got.Error.String != VolumeMissingMessage || got.Health.String != "missing" {
		t.Fatalf("row %s / %q / %s", got.Status, got.Error.String, got.Health.String)
	}
}

func TestRealReconcileReportsOrphansAndDeletesNothing(t *testing.T) {
	rr := newRealRecon(t, "postgres", "17", 183)
	ctx := context.Background()
	ghost := uuid.NewString()
	cname, vname := "test-hj-orphan-"+ghost[:8], "test-hj-orphan-vol-"+ghost[:8]
	t.Cleanup(func() {
		_, _, _ = rr.cd.docker(ctx, nil, nil, "rm", "-f", "-v", cname)
		_, _, _ = rr.cd.docker(ctx, nil, nil, "volume", "rm", "-f", vname)
	})
	if _, err := rr.cd.must(ctx, "volume", "create", "--label", contracts.LabelDatabase+"="+ghost, vname); err != nil {
		t.Fatal(err)
	}
	if _, err := rr.cd.must(ctx, "run", "-d", "--name", cname, "--label", contracts.LabelDatabase+"="+ghost, "redis:7-alpine", "sleep", "600"); err != nil {
		t.Fatal(err)
	}
	if err := rr.r.Run(ctx); err != nil {
		t.Fatal(err)
	}
	o := rr.r.Orphans
	// Other packages' integration tests create databases on the same Docker at
	// the same time, so only this test's own objects are checked.
	if !slices.Contains(o.Containers, cname) || !slices.Contains(o.Volumes, vname) {
		t.Fatalf("the orphan was not reported: %+v", o)
	}
	if slices.Contains(o.Containers, rr.row.ContainerName.String) || slices.Contains(o.Volumes, rr.row.VolumeName.String) {
		t.Fatalf("a known database was reported as an orphan: %+v", o)
	}
	if st, _ := rr.cd.InspectState(ctx, cname); !st.Running {
		t.Fatal("an orphan container was touched")
	}
	if ok, _ := rr.cd.VolumeExists(ctx, vname); !ok {
		t.Fatal("an orphan volume was removed")
	}
	// The deploy reconcile lists modulo.app containers; a database is not one.
	cs, err := rr.cd.ListByLabel(ctx, map[string]string{contracts.LabelApp: ""})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range cs {
		if c.Name == rr.row.ContainerName.String || c.Name == cname {
			t.Fatalf("%s is listed as an app container", c.Name)
		}
	}
}

func TestRealAgentRestartedMidCreate(t *testing.T) {
	f, cd := realFixture(t, "postgres", "17", 184)
	ctx := context.Background()
	f.svc.Log = slog.New(slog.NewTextHandler(io.Discard, nil))
	// The first attempt dies (context cancelled, as at agent shutdown) once the
	// container exists but before the database is initialised and ready.
	short, cancel := context.WithCancel(ctx)
	go func() {
		for {
			if st, _ := cd.InspectState(ctx, f.row.ContainerName.String); st.Exists {
				time.Sleep(500 * time.Millisecond)
				cancel()
				return
			}
			time.Sleep(100 * time.Millisecond)
		}
	}()
	err := f.svc.HandleCreate(short, f.job(contracts.JobDatabaseCreate))
	if err == nil {
		t.Skip("the create finished before it could be interrupted")
	}
	row := f.st.snapshot()
	if row.Status != "creating" {
		t.Fatalf("an interrupted create left status %q", row.Status)
	}
	// Reconcile finds a creating row with no job for 5 minutes and requeues it.
	row.UpdatedAt = time.Now().Add(-time.Hour)
	row.CreatedBy = uuid.NullUUID{UUID: f.user, Valid: true}
	ms := newMemStore(row)
	r := &reconciler{Service: f.svc, rs: ms, now: time.Now}
	if err := r.Run(ctx); err != nil {
		t.Fatal(err)
	}
	if len(ms.jobs) != 1 || ms.jobs[0].Type != string(contracts.JobDatabaseCreate) {
		t.Fatalf("jobs %+v", ms.jobs)
	}
	// The requeued job converges on the same passwords and volume.
	pwBefore := string(row.SealedPassword)
	if err := f.svc.HandleCreate(ctx, f.job(contracts.JobDatabaseCreate)); err != nil {
		t.Fatal(err)
	}
	f.requireStatus("ready")
	if string(f.st.snapshot().SealedPassword) != pwBefore {
		t.Fatal("the retry generated new passwords")
	}
	c, err := pgConnect(ctx, containerIP(t, cd, f), "app", f.pw(0))
	if err != nil {
		t.Fatalf("app login after the retry: %v", err)
	}
	c.Close(ctx)
}

// sizedDocker reports a chosen volume size, so the quota thresholds can be
// crossed without writing gigabytes.
type sizedDocker struct {
	*realDocker
	bytes map[string]int64
}

func (s *sizedDocker) VolumeSizes(context.Context, string) (map[string]int64, error) {
	return s.bytes, nil
}

func TestRealReadOnlyGuardSwitchesOnAndOff(t *testing.T) {
	rr := newRealRecon(t, "postgres", "18", 185)
	ctx := context.Background()
	sz := &sizedDocker{realDocker: rr.cd, bytes: map[string]int64{}}
	u := &usageLoop{
		store: rr.ms, docker: sz, sealer: rr.seals, locker: &fakeLocker{},
		log: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	quota := int64(rr.row.DiskQuotaMb) << 20
	ip := containerIP(t, rr.cd, rr.fixture)
	vol := rr.row.VolumeName.String
	pass := func(size int64) {
		sz.bytes[vol] = size
		if err := u.Run(ctx); err != nil {
			t.Fatal(err)
		}
	}
	write := func() error {
		c, err := pgConnect(ctx, ip, "app", rr.pw(0))
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close(ctx)
		_, err = c.Exec(ctx, "CREATE TABLE IF NOT EXISTS g (v int); INSERT INTO g VALUES (1)")
		return err
	}
	if err := write(); err != nil {
		t.Fatalf("a normal write failed: %v", err)
	}

	pass(quota * 110 / 100) // over quota, below the guard
	if got := rr.ms.row(rr.id()); !got.OverQuota || got.ReadOnlyGuard {
		t.Fatalf("at 110%%: over=%v guard=%v", got.OverQuota, got.ReadOnlyGuard)
	}
	if err := write(); err != nil {
		t.Fatalf("writes must still work over quota: %v", err)
	}

	pass(quota * 125 / 100)
	if !rr.ms.row(rr.id()).ReadOnlyGuard {
		t.Fatal("the guard did not switch on")
	}
	err := write()
	if err == nil || !strings.Contains(err.Error(), "read-only transaction") {
		t.Fatalf("a write with the guard on: %v", err)
	}
	// It is a soft guard: a session can step around it. Pin that, so nobody
	// mistakes it for a hard limit.
	c, err := pgConnect(ctx, ip, "app", rr.pw(0))
	if err != nil {
		t.Fatal(err)
	}
	mustExec(t, c, "SET default_transaction_read_only = off")
	mustExec(t, c, "INSERT INTO g VALUES (2)")
	c.Close(ctx)
	// The read-only roles keep reading.
	ro, err := pgConnect(ctx, ip, "modulo_ro", rr.pw(1))
	if err != nil {
		t.Fatal(err)
	}
	mustExec(t, ro, "SELECT * FROM g")
	ro.Close(ctx)

	pass(quota * 105 / 100) // inside the band: stays on
	if !rr.ms.row(rr.id()).ReadOnlyGuard {
		t.Fatal("the guard dropped inside the hysteresis band")
	}
	pass(quota * 90 / 100)
	if got := rr.ms.row(rr.id()); got.ReadOnlyGuard || got.OverQuota {
		t.Fatalf("below 100%%: over=%v guard=%v", got.OverQuota, got.ReadOnlyGuard)
	}
	if err := write(); err != nil {
		t.Fatalf("writes did not come back: %v", err)
	}
	for _, a := range []string{AuditReadOnlyGuardOn, AuditReadOnlyGuardOff, AuditQuotaWarning, AuditQuotaOver} {
		found := false
		for _, x := range rr.ms.auditActions() {
			found = found || x == a
		}
		if !found {
			t.Fatalf("no %s audit row in %v", a, rr.ms.auditActions())
		}
	}
}
