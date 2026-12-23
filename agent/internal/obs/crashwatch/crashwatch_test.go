package crashwatch

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/agent/internal/deps"
	"github.com/ashis05/modulo/agent/internal/dockerx"
	"github.com/ashis05/modulo/agent/internal/obs"
	"github.com/ashis05/modulo/agent/internal/obs/redact"
	"github.com/ashis05/modulo/contracts"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
)

// memStore is the watcher's database in memory.
type memStore struct {
	mu       sync.Mutex
	apps     map[uuid.UUID]db.GetCrashAppTargetRow
	dbs      map[string]db.GetCrashDatabaseTargetRow
	rows     []db.InsertRuntimeEventParams
	panicOn  string
	insertFn func() error
}

func (m *memStore) GetCrashAppTarget(_ context.Context, id uuid.UUID) (db.GetCrashAppTargetRow, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.panicOn == "app" {
		panic("boom with a secret value")
	}
	r, ok := m.apps[id]
	if !ok {
		return r, errors.New("not found")
	}
	return r, nil
}

func (m *memStore) GetCrashDatabaseTarget(_ context.Context, name string) (db.GetCrashDatabaseTargetRow, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, ok := m.dbs[name]
	if !ok {
		return r, errors.New("not found")
	}
	return r, nil
}

func (m *memStore) InsertRuntimeEvent(_ context.Context, p db.InsertRuntimeEventParams) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.insertFn != nil {
		if err := m.insertFn(); err != nil {
			return 0, err
		}
	}
	m.rows = append(m.rows, p)
	return int64(len(m.rows)), nil
}

func (m *memStore) SetRuntimeEventLines(_ context.Context, a db.SetRuntimeEventLinesParams) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if a.ID < 1 || int(a.ID) > len(m.rows) {
		return errors.New("no such row")
	}
	if !m.rows[a.ID-1].LastLines.Valid {
		m.rows[a.ID-1].LastLines = pgtype.Text{String: a.LastLines, Valid: true}
	}
	return nil
}

func (m *memStore) ListCrashAppContainers(context.Context) ([]db.ListCrashAppContainersRow, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []db.ListCrashAppContainersRow
	for _, a := range m.apps {
		if a.Status == "live" {
			out = append(out, db.ListCrashAppContainersRow{DeploymentID: a.DeploymentID, ContainerName: a.ContainerName, AppID: a.AppID, ProjectID: a.ProjectID})
		}
	}
	return out, nil
}

func (m *memStore) ListCrashDatabaseContainers(context.Context) ([]db.ListCrashDatabaseContainersRow, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []db.ListCrashDatabaseContainersRow
	for n, d := range m.dbs {
		out = append(out, db.ListCrashDatabaseContainersRow{ID: d.ID, ProjectID: d.ProjectID, ContainerName: pgtype.Text{String: n, Valid: true}})
	}
	return out, nil
}

func (m *memStore) MaxRuntimeRestartCount(_ context.Context, name string) (int32, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var max int32
	for _, r := range m.rows {
		if r.ContainerName == name && r.RestartCount > max {
			max = r.RestartCount
		}
	}
	return max, nil
}

func (m *memStore) RuntimeEventSince(_ context.Context, a db.RuntimeEventSinceParams) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, r := range m.rows {
		if r.ContainerName == a.ContainerName && !r.OccurredAt.Before(a.Since) {
			return true, nil
		}
	}
	return false, nil
}

func (m *memStore) RuntimeGoneRecorded(_ context.Context, name string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, r := range m.rows {
		if r.ContainerName == name && r.Kind == "exit" && !r.ExitCode.Valid {
			return true, nil
		}
	}
	return false, nil
}

func (m *memStore) kinds() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []string
	for _, r := range m.rows {
		out = append(out, r.Kind)
	}
	return out
}

type logBuf struct {
	mu sync.Mutex
	b  strings.Builder
}

func (l *logBuf) Write(p []byte) (int, error) { l.mu.Lock(); defer l.mu.Unlock(); return l.b.Write(p) }
func (l *logBuf) String() string              { l.mu.Lock(); defer l.mu.Unlock(); return l.b.String() }

type fixture struct {
	w       *Watcher
	store   *memStore
	docker  *dockerx.Fake
	logs    *logBuf
	project uuid.UUID
	app     uuid.UUID
	dep     uuid.UUID
	cname   string
	dbID    uuid.UUID
	dbName  string
	now     time.Time
	mu      sync.Mutex
}

const secret = "hunter2-S3cr3t-value"

func newFixture(t *testing.T) *fixture {
	t.Helper()
	f := &fixture{project: uuid.New(), app: uuid.New(), dep: uuid.MustParse("00000000-0000-4000-8000-0000aaaaaaaa"), dbID: uuid.New(), now: time.Now()}
	f.cname = "modulo-web-aaaaaaaa"
	f.dbName = "modulo-db-" + strings.ReplaceAll(f.dbID.String(), "-", "")[24:]
	f.store = &memStore{
		apps: map[uuid.UUID]db.GetCrashAppTargetRow{f.dep: {
			DeploymentID: f.dep, Status: "live", ContainerName: pgtype.Text{String: f.cname, Valid: true}, AppID: f.app, Slug: "web", ProjectID: f.project}},
		dbs: map[string]db.GetCrashDatabaseTargetRow{f.dbName: {ID: f.dbID, ProjectID: f.project, Status: "ready", ContainerName: pgtype.Text{String: f.dbName, Valid: true}}},
	}
	f.docker = &dockerx.Fake{}
	f.logs = &logBuf{}
	f.w = New(deps.Deps{Docker: f.docker, Log: slog.New(slog.NewTextHandler(f.logs, nil))})
	f.w.Store = f.store
	f.w.Now = func() time.Time { f.mu.Lock(); defer f.mu.Unlock(); return f.now }
	f.w.LoadRedactor = func(context.Context, obs.Target) (*redact.Redactor, error) { return redact.New([]string{secret}), nil }
	f.w.Opt.LogsIdle = 20 * time.Millisecond
	f.w.Sleep = func(time.Duration) {}
	return f
}

func (f *fixture) advance(d time.Duration) { f.mu.Lock(); f.now = f.now.Add(d); f.mu.Unlock() }

func (f *fixture) appLabels() map[string]string {
	return map[string]string{contracts.LabelProject: f.project.String(), contracts.LabelApp: "web", contracts.LabelDeployment: f.dep.String()}
}

func (f *fixture) dbLabels() map[string]string {
	return map[string]string{contracts.LabelProject: f.project.String(), contracts.LabelDatabase: f.dbID.String(), contracts.LabelKind: contracts.KindDatabase}
}

func ip(n int) *int { return &n }

func (f *fixture) die(name string, labels map[string]string, code int) {
	f.w.Handle(context.Background(), dockerx.ContainerEvent{Action: "die", Name: name, Labels: labels, ExitCode: ip(code), Time: f.w.Now()})
}

func TestACrashGivesOneExitRowWithTheRightFacts(t *testing.T) {
	f := newFixture(t)
	f.docker.Obs.Restarts = map[string]dockerx.RestartInfo{f.cname: {Exists: true, Restarting: true, RestartCount: 2, ExitCode: 3,
		StartedAt: f.now.Add(-90 * time.Second), FinishedAt: f.now}}
	f.docker.Obs.Logs = map[string][]dockerx.LogLine{f.cname: {{Text: "booting"}, {Text: "fatal: cannot use " + secret}}}
	f.die(f.cname, f.appLabels(), 3)
	if len(f.store.rows) != 1 {
		t.Fatalf("rows %v", f.store.kinds())
	}
	r := f.store.rows[0]
	if r.Kind != "exit" || r.ExitCode.Int32 != 3 || r.RestartCount != 3 || r.UptimeSeconds.Int32 != 90 || r.OomKilled ||
		!r.AppID.Valid || r.DatabaseID.Valid || r.DeploymentID.UUID != f.dep || r.ProjectID != f.project {
		t.Fatalf("%+v", r)
	}
	if !r.LastLines.Valid || strings.Contains(r.LastLines.String, secret) || r.LastLines.String != "booting\nfatal: cannot use "+redact.Marker {
		t.Fatalf("last lines %q", r.LastLines.String)
	}
	if strings.Contains(f.logs.String(), secret) || strings.Contains(f.logs.String(), "booting") {
		t.Fatal("log text reached the agent's log")
	}
}

func TestOOMFromTheEventOrTheInspect(t *testing.T) {
	f := newFixture(t)
	f.w.Handle(context.Background(), dockerx.ContainerEvent{Action: "oom", Name: f.cname, Labels: f.appLabels()})
	f.docker.Obs.Restarts = map[string]dockerx.RestartInfo{f.cname: {Exists: true}}
	f.die(f.cname, f.appLabels(), 137)
	f.advance(time.Minute)
	f.docker.Obs.Restarts[f.cname] = dockerx.RestartInfo{Exists: true, OOMKilled: true}
	f.die(f.cname, f.appLabels(), 137)
	if k := f.store.kinds(); len(k) != 2 || k[0] != "oom" || k[1] != "oom" || !f.store.rows[0].OomKilled || !f.store.rows[1].OomKilled {
		t.Fatalf("%v", k)
	}
	// A plain die long after an oom is just an exit.
	f.advance(time.Hour)
	f.docker.Obs.Restarts[f.cname] = dockerx.RestartInfo{Exists: true}
	f.die(f.cname, f.appLabels(), 1)
	if k := f.store.kinds(); k[2] != "exit" {
		t.Fatalf("%v", k)
	}
}

func TestADeliberateStopGivesNoRow(t *testing.T) {
	f := newFixture(t)
	f.w.Handle(context.Background(), dockerx.ContainerEvent{Action: "kill", Name: f.cname, Labels: f.appLabels(), Signal: "15"})
	f.advance(2 * time.Second)
	f.die(f.cname, f.appLabels(), 143)
	// A database restart is the same.
	f.w.Handle(context.Background(), dockerx.ContainerEvent{Action: "kill", Name: f.dbName, Labels: f.dbLabels(), Signal: "15"})
	f.die(f.dbName, f.dbLabels(), 0)
	if len(f.store.rows) != 0 {
		t.Fatalf("rows %v", f.store.kinds())
	}
	// 16 seconds after a kill, a die is a crash again.
	f.advance(16 * time.Second)
	f.docker.Obs.Restarts = map[string]dockerx.RestartInfo{f.cname: {Exists: true}}
	f.die(f.cname, f.appLabels(), 1)
	if len(f.store.rows) != 1 {
		t.Fatalf("rows %v", f.store.kinds())
	}
}

func TestSupersededOrForgedContainersAreIgnored(t *testing.T) {
	f := newFixture(t)
	f.docker.Obs.Restarts = map[string]dockerx.RestartInfo{f.cname: {Exists: true}, "x": {Exists: true}}
	// The deployment was superseded by a deploy: not live, so no crash.
	row := f.store.apps[f.dep]
	row.Status = "superseded"
	f.store.apps[f.dep] = row
	f.die(f.cname, f.appLabels(), 1)
	row.Status = "live"
	f.store.apps[f.dep] = row

	forged := []map[string]string{
		{contracts.LabelProject: f.project.String(), contracts.LabelApp: "someone-else", contracts.LabelDeployment: f.dep.String()}, // wrong app slug
		{contracts.LabelProject: uuid.NewString(), contracts.LabelApp: "web", contracts.LabelDeployment: f.dep.String()},            // wrong project
		{contracts.LabelProject: f.project.String(), contracts.LabelApp: "web", contracts.LabelDeployment: uuid.NewString()},        // no such deployment
		{contracts.LabelProject: f.project.String(), contracts.LabelApp: "web", contracts.LabelDeployment: "not-a-uuid"},            // junk
		{contracts.LabelProject: f.project.String(), contracts.LabelDeployment: f.dep.String(), contracts.LabelProbe: "1"},          // a probe: no modulo.app
		{contracts.LabelProject: f.project.String()}, // a platform helper
		{contracts.LabelProject: f.project.String(), contracts.LabelApp: "web", contracts.LabelDeployment: f.dep.String(), contracts.LabelDatabase: f.dbID.String()}, // both
	}
	for i, l := range forged {
		f.advance(time.Hour)
		f.die(f.cname, l, 1)
		f.die("x", l, 1) // and a name that is not the deployment's
		_ = i
	}
	// A database label with the wrong id or project, or a name that is no database's.
	bad := f.dbLabels()
	bad[contracts.LabelDatabase] = uuid.NewString()
	f.die(f.dbName, bad, 1)
	f.die("modulo-db-00000000", f.dbLabels(), 1)
	notKind := f.dbLabels()
	delete(notKind, contracts.LabelKind)
	f.die(f.dbName, notKind, 1)
	if len(f.store.rows) != 0 {
		t.Fatalf("rows %v", f.store.kinds())
	}
	// And the container name must be the deployment's own.
	f.die("modulo-web-bbbbbbbb", f.appLabels(), 1)
	if len(f.store.rows) != 0 {
		t.Fatal("a container with another name was recorded")
	}
}

func TestADatabaseOOMIsRecordedWithItsDatabaseID(t *testing.T) {
	f := newFixture(t)
	f.docker.Obs.Restarts = map[string]dockerx.RestartInfo{f.dbName: {Exists: true, OOMKilled: true, RestartCount: 1}}
	f.die(f.dbName, f.dbLabels(), 137)
	if len(f.store.rows) != 1 {
		t.Fatal("no row")
	}
	r := f.store.rows[0]
	if r.Kind != "oom" || !r.DatabaseID.Valid || r.DatabaseID.UUID != f.dbID || r.AppID.Valid || r.DeploymentID.Valid {
		t.Fatalf("%+v", r)
	}
}

func TestACrashLoopMakesOneRowAndBoundedDockerWork(t *testing.T) {
	f := newFixture(t)
	f.docker.Obs.Restarts = map[string]dockerx.RestartInfo{f.cname: {Exists: true, Restarting: true}}
	f.docker.Obs.Logs = map[string][]dockerx.LogLine{f.cname: {{Text: "crash"}}}
	for i := 0; i < 200; i++ { // 200 crashes in under a minute
		f.advance(200 * time.Millisecond)
		f.die(f.cname, f.appLabels(), 1)
	}
	if k := f.store.kinds(); len(k) != 2 || k[0] != "exit" || k[1] != "restart_loop" {
		t.Fatalf("rows %v", k)
	}
	if n := len(f.docker.CallsTo("InspectRestart")); n != 2 {
		t.Fatalf("%d inspects for 200 crashes", n)
	}
	if n := len(f.docker.CallsTo("FollowLogs")); n != 2 {
		t.Fatalf("%d log reads for 200 crashes", n)
	}
	// The loop ends after 5 quiet minutes; the next crash is an ordinary exit again.
	f.advance(6 * time.Minute)
	f.die(f.cname, f.appLabels(), 1)
	if k := f.store.kinds(); len(k) != 3 || k[2] != "exit" {
		t.Fatalf("rows %v", k)
	}
}

func TestLastLinesAreRedactedBoundedAndOptional(t *testing.T) {
	f := newFixture(t)
	f.docker.Obs.Restarts = map[string]dockerx.RestartInfo{f.cname: {Exists: true}}
	var lines []dockerx.LogLine
	for i := 0; i < 30; i++ { // 30 lines of 500 bytes: only the last 20 are read, and 4 KB fit
		lines = append(lines, dockerx.LogLine{Text: strings.Repeat("x", 490) + " n" + string(rune('a'+i%26)) + secret})
	}
	f.docker.Obs.Logs = map[string][]dockerx.LogLine{f.cname: lines}
	f.die(f.cname, f.appLabels(), 1)
	got := f.store.rows[0].LastLines.String
	if len(got) > 4096 || len(got) < 3000 || strings.Contains(got, secret) || strings.Contains(got, "S3cr3t") {
		t.Fatalf("%d bytes, secret shown: %v", len(got), strings.Contains(got, "S3cr3t"))
	}
	if !strings.HasSuffix(got, redact.Marker) || strings.Count(got, "\n") >= 20 {
		t.Fatal("the newest lines must be kept, and at most 20")
	}

	// A line over 4 KB is already cut by the redactor; NUL bytes cannot reach Postgres.
	f.advance(time.Hour)
	f.docker.Obs.Logs = map[string][]dockerx.LogLine{f.cname: {{Text: "a\x00b " + strings.Repeat("y", 10000)}}}
	f.die(f.cname, f.appLabels(), 1)
	if got := f.store.rows[1].LastLines.String; len(got) > 4096 || strings.Contains(got, "\x00") {
		t.Fatalf("%d bytes", len(got))
	}

	// No redactor: the facts are stored, without lines.
	f.advance(time.Hour)
	f.w.LoadRedactor = func(context.Context, obs.Target) (*redact.Redactor, error) { return nil, errors.New("cannot open") }
	f.docker.Obs.Logs = map[string][]dockerx.LogLine{f.cname: {{Text: "secret " + secret}}}
	before := len(f.docker.CallsTo("FollowLogs"))
	f.die(f.cname, f.appLabels(), 9)
	r := f.store.rows[2]
	if r.LastLines.Valid || r.ExitCode.Int32 != 9 || len(f.docker.CallsTo("FollowLogs")) != before {
		t.Fatalf("%+v", r)
	}
	// No logs at all (the container is gone): the row has no lines either.
	f.advance(time.Hour)
	f.w.LoadRedactor = func(context.Context, obs.Target) (*redact.Redactor, error) { return redact.New(nil), nil }
	f.docker.Obs.Logs = nil
	f.die(f.cname, f.appLabels(), 2)
	if f.store.rows[3].LastLines.Valid {
		t.Fatal("no lines expected")
	}
}

func TestAStepThatPanicsOrFailsNeverStopsTheWatcher(t *testing.T) {
	f := newFixture(t)
	f.store.panicOn = "app"
	f.docker.Obs.Restarts = map[string]dockerx.RestartInfo{f.cname: {Exists: true, Running: true}, f.dbName: {Exists: true, Running: true}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() { f.w.Opt.MinBackoff = time.Millisecond; f.w.Run(ctx); close(done) }()
	for end := time.Now().Add(5 * time.Second); len(f.docker.CallsTo("WatchContainerEvents")) == 0 && time.Now().Before(end); {
		time.Sleep(5 * time.Millisecond)
	}
	f.docker.EmitEvent(dockerx.ContainerEvent{Action: "die", Name: f.cname, Labels: f.appLabels(), ExitCode: ip(1)})
	f.store.mu.Lock()
	f.store.panicOn = ""
	f.store.mu.Unlock()
	f.docker.EmitEvent(dockerx.ContainerEvent{Action: "die", Name: f.cname, Labels: f.appLabels(), ExitCode: ip(2)})
	for end := time.Now().Add(5 * time.Second); len(f.store.kinds()) == 0 && time.Now().Before(end); {
		time.Sleep(5 * time.Millisecond)
	}
	if k := f.store.kinds(); len(k) != 1 {
		t.Fatalf("rows %v", k)
	}
	if strings.Contains(f.logs.String(), "secret value") {
		t.Fatal("a panic's text reached the log")
	}
	// A broken stream is opened again.
	f.docker.BreakEvents(io.ErrUnexpectedEOF)
	for end := time.Now().Add(5 * time.Second); len(f.docker.CallsTo("WatchContainerEvents")) < 2 && time.Now().Before(end); {
		time.Sleep(5 * time.Millisecond)
	}
	if len(f.docker.CallsTo("WatchContainerEvents")) < 2 {
		t.Fatal("the watcher did not subscribe again")
	}
	// A failing insert is logged and skipped.
	f.store.mu.Lock()
	f.store.insertFn = func() error { return errors.New("db down") }
	f.store.mu.Unlock()
	f.advance(time.Hour)
	f.die(f.cname, f.appLabels(), 3)
	cancel()
	<-done
}

func TestCatchUpRecordsWhatHappenedWhileAwayExactlyOnce(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	t0 := f.now.Add(-time.Hour)

	// Running with a higher restart count than recorded: one "missed" row.
	f.docker.Obs.Restarts = map[string]dockerx.RestartInfo{
		f.cname:  {Exists: true, Running: true, RestartCount: 4, ExitCode: 1, FinishedAt: t0},
		f.dbName: {Exists: true, Running: true, RestartCount: 0},
	}
	f.w.CatchUp(ctx)
	f.w.CatchUp(ctx)
	if k := f.store.kinds(); len(k) != 1 || k[0] != "missed" || f.store.rows[0].RestartCount != 4 {
		t.Fatalf("rows %v", k)
	}
	// It rose again: another one. The count the event path stores does not trigger it.
	f.docker.Obs.Restarts[f.cname] = dockerx.RestartInfo{Exists: true, Running: true, RestartCount: 6, FinishedAt: t0}
	f.w.CatchUp(ctx)
	f.w.CatchUp(ctx)
	if k := f.store.kinds(); len(k) != 2 {
		t.Fatalf("rows %v", k)
	}

	// A stopped container: one exit row, not one per hour.
	f.docker.Obs.Restarts[f.cname] = dockerx.RestartInfo{Exists: true, Running: false, ExitCode: 2, FinishedAt: t0.Add(time.Minute), StartedAt: t0, RestartCount: 6}
	f.docker.Obs.Logs = map[string][]dockerx.LogLine{f.cname: {{Text: "last words " + secret}}}
	for i := 0; i < 3; i++ {
		f.w.CatchUp(ctx)
		f.advance(time.Hour)
	}
	k := f.store.kinds()
	if len(k) != 3 || k[2] != "exit" || f.store.rows[2].ExitCode.Int32 != 2 || !f.store.rows[2].OccurredAt.Equal(t0.Add(time.Minute)) ||
		strings.Contains(f.store.rows[2].LastLines.String, secret) {
		t.Fatalf("rows %v", k)
	}

	// A missing container: one exit row without an exit code, not one per hour.
	f.docker.Obs.Restarts[f.dbName] = dockerx.RestartInfo{}
	for i := 0; i < 3; i++ {
		f.w.CatchUp(ctx)
		f.advance(time.Hour)
	}
	if k := f.store.kinds(); len(k) != 4 || k[3] != "exit" || f.store.rows[3].ExitCode.Valid || !f.store.rows[3].DatabaseID.Valid {
		t.Fatalf("rows %v", k)
	}

	// A deliberate stop this process saw (a kill just before) is not a crash.
	f.w.Handle(ctx, dockerx.ContainerEvent{Action: "kill", Name: f.cname, Labels: f.appLabels(), Signal: "15"})
	f.docker.Obs.Restarts[f.cname] = dockerx.RestartInfo{Exists: true, Running: false, ExitCode: 143, FinishedAt: f.now.Add(time.Second)}
	f.w.CatchUp(ctx)
	if k := f.store.kinds(); len(k) != 4 {
		t.Fatalf("rows %v", k)
	}
}

func TestCatchUpLeavesAContainerAloneWhileItsDieEventIsFresh(t *testing.T) {
	f := newFixture(t)
	f.docker.Obs.Restarts = map[string]dockerx.RestartInfo{f.cname: {Exists: true, Restarting: true, RestartCount: 0}, f.dbName: {Exists: true, Running: true}}
	f.die(f.cname, f.appLabels(), 1) // stores restart_count 1 (the coming restart)
	f.docker.Obs.Restarts[f.cname] = dockerx.RestartInfo{Exists: true, Running: true, RestartCount: 1}
	f.w.CatchUp(context.Background())
	if k := f.store.kinds(); len(k) != 1 {
		t.Fatalf("a restart the event path recorded was reported again: %v", k)
	}
	// Even outside the fresh window the stored count (1) covers it.
	f.advance(time.Hour)
	f.w.CatchUp(context.Background())
	if k := f.store.kinds(); len(k) != 1 {
		t.Fatalf("%v", k)
	}
}

func TestFitKeepsTheNewestLinesUnder4KB(t *testing.T) {
	if fit(nil).Valid {
		t.Fatal("no lines, no text")
	}
	var lines []string
	for i := 0; i < 10; i++ {
		lines = append(lines, strings.Repeat("a", 1000))
	}
	got := fit(lines).String
	if len(got) > 4096 || strings.Count(got, "\n") != 3 {
		t.Fatalf("%d bytes, %d newlines", len(got), strings.Count(got, "\n"))
	}
}
