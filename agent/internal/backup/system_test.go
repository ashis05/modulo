package backup

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/contracts"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

func TestSystemObjectKeyLayout(t *testing.T) {
	ts := time.Date(2026, 12, 10, 22, 30, 5, 0, time.FixedZone("x", 3600)) // 21:30:05 UTC
	cases := map[string]string{
		"db":     "modulo/system/db/20261210T213005Z.sql.gz.age",
		"keys":   "modulo/system/keys/20261210T213005Z.tar.gz.age",
		"routes": "modulo/system/routes/20261210T213005Z.tar.gz.age",
	}
	for kind, want := range cases {
		if got := SystemObjectKey("modulo/", kind, ts); got != want {
			t.Errorf("%s: %s, want %s", kind, got, want)
		}
	}
}

func tarNames(t *testing.T, b []byte) map[string]string {
	t.Helper()
	out := map[string]string{}
	tr := tar.NewReader(bytes.NewReader(b))
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return out
		}
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(tr)
		out[h.Name] = string(body)
	}
}

func TestTarProducerLayout(t *testing.T) {
	root := t.TempDir()
	keys, sec := filepath.Join(root, "k"), filepath.Join(root, "s")
	for _, d := range []string{keys, filepath.Join(sec, "sub"), filepath.Join(root, "empty")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write := func(p, c string) {
		if err := os.WriteFile(p, []byte(c), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(keys, "agent.key"), "KEYBYTES")
	write(filepath.Join(sec, "db-password"), "PW")
	write(filepath.Join(sec, "sub", "x"), "X")
	if err := os.Symlink("/etc/passwd", filepath.Join(sec, "link")); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	err := TarProducer(TarDir{Name: "keys", Path: keys, Required: true}, TarDir{Name: "secrets", Path: sec})(context.Background(), &buf)
	if err != nil {
		t.Fatal(err)
	}
	got := tarNames(t, buf.Bytes())
	var names []string
	for n := range got {
		names = append(names, n)
	}
	sort.Strings(names)
	want := []string{"keys/", "keys/agent.key", "secrets/", "secrets/db-password", "secrets/sub/", "secrets/sub/x"}
	if !reflect.DeepEqual(names, want) {
		t.Fatalf("entries %v, want %v (symlinks must be skipped)", names, want)
	}
	if got["keys/agent.key"] != "KEYBYTES" || got["secrets/db-password"] != "PW" {
		t.Fatal("contents wrong")
	}

	// A required folder with no file, and a missing folder, fail with a fixed code.
	for name, d := range map[string]TarDir{
		"empty":   {Name: "keys", Path: filepath.Join(root, "empty"), Required: true},
		"missing": {Name: "keys", Path: filepath.Join(root, "nope")},
	} {
		err := TarProducer(d)(context.Background(), io.Discard)
		if CodeOf(err) != contracts.BackupErrDumpFailed {
			t.Errorf("%s: code %q", name, CodeOf(err))
		}
	}
	// An empty folder that is not required is fine (routes can be empty).
	if err := TarProducer(TarDir{Name: "dynamic", Path: filepath.Join(root, "empty")})(context.Background(), io.Discard); err != nil {
		t.Fatal(err)
	}
	// A cancelled context stops it.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := TarProducer(TarDir{Name: "keys", Path: keys})(ctx, io.Discard); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancel: %v", err)
	}
}

type fakeExec struct {
	container string
	cmd       []string
	env       []string
	out       string
	code      int
	err       error
}

func (f *fakeExec) ExecStream(_ context.Context, name string, cmd, env []string, out io.Writer) (int, error) {
	f.container, f.cmd, f.env = name, cmd, env
	if f.err != nil {
		return 0, f.err
	}
	_, _ = io.WriteString(out, f.out)
	return f.code, nil
}

func TestDumpProducerUsesConfiguredRoleAndDatabase(t *testing.T) {
	f := &fakeExec{out: "SELECT 1;"}
	s := &Service{Exec: f, Sys: SystemConfig{DBContainer: "modulo-db-1", DBUser: "modulo", DBName: "modulo"}}
	if err := s.dumpProducer()(context.Background(), io.Discard); err != nil {
		t.Fatal(err)
	}
	if joined := strings.Join(f.cmd, " "); !strings.Contains(joined, "-U modulo -d modulo ") {
		t.Fatalf("command %s", joined)
	}
}

func TestDumpProducer(t *testing.T) {
	f := &fakeExec{out: "SELECT 1;"}
	s := &Service{Exec: f, Sys: SystemConfig{DBContainer: "modulo-db-1"}}
	var buf bytes.Buffer
	if err := s.dumpProducer()(context.Background(), &buf); err != nil || buf.String() != "SELECT 1;" {
		t.Fatalf("%v %q", err, buf.String())
	}
	if f.container != "modulo-db-1" {
		t.Fatalf("container %q", f.container)
	}
	joined := strings.Join(f.cmd, " ")
	for _, want := range []string{"pg_dump", "-U modulo", "-d modulo", "-h /var/run/postgresql", "--exclude-table-data=public.db_dump_chunks",
		"--exclude-table-data=public.db_results", "--exclude-table-data=public.obs_results"} {
		if !strings.Contains(joined, want) {
			t.Errorf("command lacks %q: %s", want, joined)
		}
	}
	if len(f.env) != 0 {
		t.Fatal("no env expected: the local socket is trusted, a password must never be passed")
	}

	f = &fakeExec{code: 1}
	s.Exec = f
	if CodeOf(s.dumpProducer()(context.Background(), io.Discard)) != contracts.BackupErrDumpFailed {
		t.Fatal("non-zero exit must be dump_failed")
	}
	f = &fakeExec{err: errors.New("exec in modulo-db-1: secret host detail")}
	s.Exec = f
	err := s.dumpProducer()(context.Background(), io.Discard)
	if CodeOf(err) != contracts.BackupErrDumpFailed || strings.Contains(err.Error(), "secret") {
		t.Fatalf("an exec error must become the fixed code: %v", err)
	}
	// The consumer failing is not a failed dump.
	f = &fakeExec{err: errors.New("exec stream: the output writer failed")}
	s.Exec = f
	if err := s.dumpProducer()(context.Background(), io.Discard); CodeOf(err) == contracts.BackupErrDumpFailed {
		t.Fatalf("sink failure reported as dump_failed")
	}
	// No Docker at all.
	s.Exec = nil
	if CodeOf(s.dumpProducer()(context.Background(), io.Discard)) != contracts.BackupErrDumpFailed {
		t.Fatal("no docker")
	}
}

// ---- schedule source, with a fake store --------------------------------------

type fakeSysStore struct {
	SystemStore
	settings db.GetSystemBackupSettingsRow
	noRow    bool
	runs     []db.ListScheduledSystemRunsSinceRow
	jobs     []db.InsertJobIfNoneQueuedParams
	queued   bool // a job is already waiting
}

func (f *fakeSysStore) GetSystemBackupSettings(context.Context) (db.GetSystemBackupSettingsRow, error) {
	if f.noRow {
		return db.GetSystemBackupSettingsRow{}, pgx.ErrNoRows
	}
	return f.settings, nil
}
func (f *fakeSysStore) ListScheduledSystemRunsSince(_ context.Context, since time.Time) ([]db.ListScheduledSystemRunsSinceRow, error) {
	var out []db.ListScheduledSystemRunsSinceRow
	for _, r := range f.runs {
		if !r.LastAt.Before(since) { // the fake uses LastAt as the start too
			out = append(out, r)
		}
	}
	return out, nil
}
func (f *fakeSysStore) InsertJobIfNoneQueued(_ context.Context, a db.InsertJobIfNoneQueuedParams) (int64, error) {
	if f.queued {
		return 0, pgx.ErrNoRows
	}
	f.jobs = append(f.jobs, a)
	f.queued = true
	return 1, nil
}

func oneRun(at time.Time, failed bool) []db.ListScheduledSystemRunsSinceRow {
	return []db.ListScheduledSystemRunsSinceRow{{RunID: uuid.New(), LastAt: at, Failed: failed}}
}

// TestSystemSourceRetry walks one day with a fake clock: a failed run is retried
// an hour after it ended, at most MaxAttempts runs, and the next slot starts over.
func TestSystemSourceRetry(t *testing.T) {
	ok := db.GetSystemBackupSettingsRow{Enabled: true, TestOk: pgtype.Bool{Bool: true, Valid: true}}
	day := func(d, h, m int) time.Time { return time.Date(2026, 12, d, h, m, 0, 0, time.UTC) }
	tick := func(f *fakeSysStore, now time.Time) int {
		t.Helper()
		f.queued = false // the queued job ran (or there was none) before this tick
		n, err := (&Service{SQ: f}).SystemSource().Enqueue(context.Background(), now)
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	run := func(f *fakeSysStore, end time.Time, failed bool) {
		f.runs = append(f.runs, db.ListScheduledSystemRunsSinceRow{RunID: uuid.New(), LastAt: end, Failed: failed})
	}

	t.Run("success means no retry", func(t *testing.T) {
		f := &fakeSysStore{settings: ok}
		if tick(f, day(10, 22, 35)) != 1 {
			t.Fatal("first run not queued")
		}
		run(f, day(10, 22, 40), false)
		for _, m := range []int{0, 60, 120, 600} {
			if tick(f, day(10, 22, 41).Add(time.Duration(m)*time.Minute)) != 0 {
				t.Fatalf("queued after a success at +%dm", m)
			}
		}
	})

	t.Run("failure retries at +1h, not before, three runs a day", func(t *testing.T) {
		f := &fakeSysStore{settings: ok}
		if tick(f, day(10, 22, 30)) != 1 {
			t.Fatal("first run not queued")
		}
		run(f, day(10, 22, 40), true) // attempt 1 failed
		if tick(f, day(10, 23, 39)) != 0 {
			t.Fatal("retried before an hour passed")
		}
		if tick(f, day(10, 23, 40)) != 1 {
			t.Fatal("no retry an hour after the failure")
		}
		run(f, day(10, 23, 50), true) // attempt 2 failed (an hour after attempt 1 was queued, ended later)
		if tick(f, day(11, 0, 49)) != 0 {
			t.Fatal("second retry came early: the hour counts from the last failure")
		}
		if tick(f, day(11, 0, 50)) != 1 {
			t.Fatal("no second retry")
		}
		run(f, day(11, 1, 0), true) // attempt 3 failed
		for _, m := range []int{0, 60, 600, 1000} {
			if tick(f, day(11, 1, 0).Add(time.Duration(m)*time.Minute)) != 0 {
				t.Fatalf("a fourth run was queued at +%dm", m)
			}
		}
		// The next day's slot runs normally and starts the count again.
		if tick(f, day(11, 22, 30)) != 1 {
			t.Fatal("next day's slot did not run")
		}
		run(f, day(11, 22, 45), true)
		if tick(f, day(11, 23, 45)) != 1 {
			t.Fatal("next day's failure was not retried")
		}
	})

	t.Run("failure then success stops", func(t *testing.T) {
		f := &fakeSysStore{settings: ok}
		run(f, day(10, 22, 40), true)
		run(f, day(10, 23, 45), false)
		if tick(f, day(11, 1, 0)) != 0 {
			t.Fatal("retried after a success")
		}
	})

	t.Run("a running attempt blocks a retry", func(t *testing.T) {
		f := &fakeSysStore{settings: ok}
		f.runs = []db.ListScheduledSystemRunsSinceRow{{RunID: uuid.New(), LastAt: day(10, 22, 31), Running: true}}
		if tick(f, day(10, 23, 59)) != 0 {
			t.Fatal("queued while a run is in progress")
		}
	})

	t.Run("disabled or untested settings queue nothing, even after failures", func(t *testing.T) {
		for _, row := range []db.GetSystemBackupSettingsRow{
			{Enabled: false, TestOk: ok.TestOk},
			{Enabled: true},
			{Enabled: true, TestOk: pgtype.Bool{Valid: true}},
		} {
			f := &fakeSysStore{settings: row, runs: oneRun(day(10, 22, 40), true)}
			if tick(f, day(10, 23, 59)) != 0 || tick(&fakeSysStore{settings: row}, day(10, 23, 59)) != 0 {
				t.Fatalf("queued for %+v", row)
			}
		}
	})
}

func TestSystemSourceDue(t *testing.T) {
	ok := db.GetSystemBackupSettingsRow{Enabled: true, TestOk: pgtype.Bool{Bool: true, Valid: true}}
	at := func(h, m int) time.Time { return time.Date(2026, 12, 10, h, m, 0, 0, time.UTC) }
	cases := []struct {
		name string
		f    *fakeSysStore
		now  time.Time
		want int
	}{
		{"before the slot, last run yesterday", &fakeSysStore{settings: ok, runs: oneRun(at(22, 31).AddDate(0, 0, -1), false)}, at(22, 29), 0},
		{"after the slot, none since", &fakeSysStore{settings: ok, runs: oneRun(at(22, 31).AddDate(0, 0, -1), false)}, at(22, 31), 1},
		{"after the slot, already ran today", &fakeSysStore{settings: ok, runs: oneRun(at(22, 40), false)}, at(23, 5), 0},
		{"downtime catch-up", &fakeSysStore{settings: ok, runs: oneRun(at(22, 31).AddDate(0, 0, -3), false)}, at(9, 0), 1},
		{"never ran", &fakeSysStore{settings: ok}, at(3, 0), 1},
		{"no settings", &fakeSysStore{noRow: true}, at(23, 0), 0},
		{"disabled", &fakeSysStore{settings: db.GetSystemBackupSettingsRow{Enabled: false, TestOk: ok.TestOk}}, at(23, 0), 0},
		{"untested", &fakeSysStore{settings: db.GetSystemBackupSettingsRow{Enabled: true}}, at(23, 0), 0},
		{"test failed", &fakeSysStore{settings: db.GetSystemBackupSettingsRow{Enabled: true, TestOk: pgtype.Bool{Valid: true}}}, at(23, 0), 0},
		{"a job is already waiting", &fakeSysStore{settings: ok, queued: true}, at(23, 0), 0},
	}
	for _, c := range cases {
		s := &Service{SQ: c.f}
		n, err := s.SystemSource().Enqueue(context.Background(), c.now)
		if err != nil || n != c.want {
			t.Errorf("%s: queued %d err %v, want %d", c.name, n, err, c.want)
		}
		if c.want == 1 && (len(c.f.jobs) != 1 || c.f.jobs[0].Type != "system_backup_run") {
			t.Errorf("%s: jobs %+v", c.name, c.f.jobs)
		}
	}
	// A second tick right after the first queues nothing (the job is waiting).
	f := &fakeSysStore{settings: ok}
	s := &Service{SQ: f}
	n1, _ := s.SystemSource().Enqueue(context.Background(), at(23, 0))
	n2, _ := s.SystemSource().Enqueue(context.Background(), at(23, 5))
	if n1 != 1 || n2 != 0 {
		t.Fatalf("double tick: %d %d", n1, n2)
	}
}

// ---- retention over done rows -------------------------------------------------

type retStore struct {
	SystemStore
	rows    []db.ListSystemBackupsDoneRow
	pruned  map[uuid.UUID]bool
	failed  map[uuid.UUID]bool
	deleted []string
}

func (r *retStore) ListSystemBackupsDone(context.Context, string) ([]db.ListSystemBackupsDoneRow, error) {
	return r.rows, nil
}
func (r *retStore) MarkSystemBackupPruned(_ context.Context, id uuid.UUID) (int64, error) {
	r.pruned[id] = true
	return 1, nil
}
func (r *retStore) SetSystemBackupPruneFailed(_ context.Context, id uuid.UUID) (int64, error) {
	r.failed[id] = true
	return 1, nil
}

type delRec struct {
	r    *retStore
	fail string
}

func (d delRec) Delete(_ context.Context, key string) error {
	if key == d.fail {
		return errors.New("nope")
	}
	d.r.deleted = append(d.r.deleted, key)
	return nil
}

func TestPruneSystemKeepsSevenDailyFourWeekly(t *testing.T) {
	r := &retStore{pruned: map[uuid.UUID]bool{}, failed: map[uuid.UUID]bool{}}
	base := time.Date(2026, 12, 1, 22, 30, 0, 0, time.UTC)
	for i := 0; i < 10; i++ {
		r.rows = append(r.rows, db.ListSystemBackupsDoneRow{ID: uuid.New(), ScheduleKind: "daily",
			ObjectKey: pgtype.Text{String: "p/system/db/d" + string(rune('a'+i)), Valid: true}, CreatedAt: base.AddDate(0, 0, i)})
	}
	for i := 0; i < 6; i++ {
		r.rows = append(r.rows, db.ListSystemBackupsDoneRow{ID: uuid.New(), ScheduleKind: "weekly",
			ObjectKey: pgtype.Text{String: "p/system/db/w" + string(rune('a'+i)), Valid: true}, CreatedAt: base.AddDate(0, 0, 7*i)})
	}
	r.rows = append(r.rows, db.ListSystemBackupsDoneRow{ID: uuid.New(), ScheduleKind: "daily", CreatedAt: base.AddDate(0, 0, -50)}) // no key: never deleted
	s := &Service{SQ: r}
	if err := s.pruneSystem(context.Background(), delRec{r: r, fail: "p/system/db/wa"}, "db"); err != nil {
		t.Fatal(err)
	}
	sort.Strings(r.deleted)
	want := []string{"p/system/db/da", "p/system/db/db", "p/system/db/dc", "p/system/db/wb"}
	if !reflect.DeepEqual(r.deleted, want) {
		t.Fatalf("deleted %v, want %v", r.deleted, want)
	}
	if len(r.pruned) != 4 || len(r.failed) != 1 {
		t.Fatalf("pruned %d failed %d (the failed delete is recorded as prune_failed)", len(r.pruned), len(r.failed))
	}
}
