package backup

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/contracts"
	"github.com/jackc/pgx/v5"
)

type fakeJobs struct {
	queued []db.InsertJobAtIfNoneQueuedParams
	exists bool
	err    error
}

func (f *fakeJobs) InsertJobAtIfNoneQueued(_ context.Context, a db.InsertJobAtIfNoneQueuedParams) (int64, error) {
	if f.err != nil {
		return 0, f.err
	}
	if f.exists {
		return 0, pgx.ErrNoRows
	}
	f.queued = append(f.queued, a)
	return 1, nil
}

func TestScheduleHandleRequeuesAndTicksEverySource(t *testing.T) {
	now := time.Date(2026, 12, 10, 22, 31, 0, 0, time.UTC)
	jobs := &fakeJobs{}
	var logs bytes.Buffer
	s := &Schedule{Q: jobs, Log: slog.New(slog.NewTextHandler(&logs, nil)), Now: func() time.Time { return now }}
	var calls []string
	s.Register(SourceFunc("system", func(_ context.Context, at time.Time) (int, error) {
		calls = append(calls, "system@"+at.Format("15:04"))
		return 1, nil
	}))
	s.Register(SourceFunc("broken", func(context.Context, time.Time) (int, error) {
		return 0, errors.New("pg said: password=hunter2-CANARY")
	}))
	s.Register(SourceFunc("projects", func(context.Context, time.Time) (int, error) {
		calls = append(calls, "projects")
		return 2, nil
	}))
	if err := s.Handle(context.Background(), db.Job{}); err != nil {
		t.Fatal(err)
	}
	if strings.Join(calls, ",") != "system@22:31,projects" {
		t.Fatalf("calls %v: a failing source must not stop the others", calls)
	}
	if len(jobs.queued) != 1 || jobs.queued[0].Type != string(contracts.JobBackupSchedule) || !jobs.queued[0].RunAfter.Equal(now.Add(ScheduleEvery)) {
		t.Fatalf("next tick %+v", jobs.queued)
	}
	if strings.Contains(logs.String(), "CANARY") || strings.Contains(logs.String(), "hunter2") || !strings.Contains(logs.String(), "code=internal") {
		t.Fatalf("log line wrong: %s", logs.String())
	}
	// A tick queued already is fine; a queue error fails the job (so it is retried).
	jobs.exists = true
	if err := s.Handle(context.Background(), db.Job{}); err != nil {
		t.Fatal(err)
	}
	jobs.err = errors.New("db down")
	if err := s.Handle(context.Background(), db.Job{}); err == nil {
		t.Fatal("a tick that cannot queue the next one must fail")
	}
}

func TestScheduleStartIsIdempotent(t *testing.T) {
	jobs := &fakeJobs{}
	s := &Schedule{Q: jobs}
	if err := s.Start(context.Background()); err != nil || len(jobs.queued) != 1 {
		t.Fatalf("%v %v", err, jobs.queued)
	}
	jobs.exists = true
	if err := s.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestSlotHelpers(t *testing.T) {
	at := func(d, h, m int) time.Time { return time.Date(2026, 12, d, h, m, 0, 0, time.UTC) }
	if got := LastSlot(at(10, 22, 29), 22, 30); !got.Equal(at(9, 22, 30)) {
		t.Fatalf("before the slot: %v", got)
	}
	if got := LastSlot(at(10, 22, 30), 22, 30); !got.Equal(at(10, 22, 30)) {
		t.Fatalf("at the slot: %v", got)
	}
	slot := at(10, 22, 30)
	if DueSince(at(10, 22, 29), slot, time.Time{}) {
		t.Fatal("due before the slot")
	}
	if !DueSince(at(10, 22, 31), slot, time.Time{}) || !DueSince(at(10, 23, 0), slot, at(9, 22, 40)) {
		t.Fatal("not due after the slot with nothing since")
	}
	if DueSince(at(10, 23, 0), slot, at(10, 22, 45)) {
		t.Fatal("due again after a run since the slot")
	}
	// Catch-up after downtime: two days later it is due once (one slot, not two).
	if !DueSince(at(12, 9, 0), LastSlot(at(12, 9, 0), 22, 30), at(10, 22, 40)) {
		t.Fatal("no catch-up")
	}
	if KindFor(at(13, 1, 0)) != contracts.BackupWeekly || KindFor(at(14, 1, 0)) != contracts.BackupDaily { // 13 Dec 2026 is a Sunday
		t.Fatal("Sunday is weekly, other days daily")
	}
}

func TestSlotOffsetStableSpreadAndInWindow(t *testing.T) {
	const window = 3 * time.Hour
	seen := map[time.Duration]bool{}
	for i := range 50 {
		id := "00000000-0000-0000-0000-0000000000" + string(rune('0'+i/10)) + string(rune('0'+i%10))
		off := SlotOffset(id, window)
		if off < 0 || off >= window {
			t.Fatalf("offset %v outside the window", off)
		}
		if off != SlotOffset(id, window) {
			t.Fatal("not stable")
		}
		seen[off] = true
	}
	if len(seen) < 45 {
		t.Fatalf("only %d distinct slots for 50 ids", len(seen))
	}
	if SlotOffset("x", 0) != 0 {
		t.Fatal("zero window")
	}
}

func TestRetryDue(t *testing.T) {
	at := func(h, m int) time.Time { return time.Date(2026, 12, 10, h, m, 0, 0, time.UTC) }
	slot := at(22, 30)
	f := func(h, m int) Attempt { return Attempt{At: at(h, m), Failed: true} }
	cases := []struct {
		name string
		now  time.Time
		a    []Attempt
		want bool
	}{
		{"before the slot", at(22, 29), nil, false},
		{"no attempt", at(22, 31), nil, true},
		{"success", at(23, 59), []Attempt{{At: at(22, 40)}}, false},
		{"running", at(23, 59), []Attempt{{At: at(22, 40), Running: true}}, false},
		{"failed, too soon", at(23, 39), []Attempt{f(22, 40)}, false},
		{"failed, an hour on", at(23, 40), []Attempt{f(22, 40)}, true},
		{"fail, fail, an hour on the last", at(23, 10).Add(time.Hour), []Attempt{f(22, 40), f(23, 10)}, true},
		{"two fails, last too recent", at(23, 59), []Attempt{f(22, 40), f(23, 10)}, false},
		{"three fails", at(23, 59).AddDate(0, 0, 0).Add(10 * time.Hour), []Attempt{f(22, 40), f(23, 10), f(23, 50)}, false},
		{"fail then success", at(23, 59).Add(3 * time.Hour), []Attempt{f(22, 40), {At: at(23, 45)}}, false},
	}
	for _, c := range cases {
		if got := RetryDue(c.now, slot, c.a); got != c.want {
			t.Errorf("%s: got %v want %v", c.name, got, c.want)
		}
	}
}
