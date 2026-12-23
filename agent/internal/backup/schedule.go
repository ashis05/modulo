package backup

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/contracts"
	"github.com/jackc/pgx/v5"
)

// ScheduleEvery is the tick of the backup_schedule system job.
const ScheduleEvery = 5 * time.Minute

// Source decides what is due and queues it. The system backup registers itself
// ("daily at 22:30 UTC"), and project backups register theirs ("each ready
// database inside its slot"). Enqueue is called on every tick, so it must be
// cheap and idempotent: "due" is a question about the database ("nothing
// finished since the last slot"), never about in-memory state, so an agent that
// was down catches up and a double tick queues nothing twice. It returns how
// many jobs it queued. Its error is logged as a fixed code only.
type Source interface {
	Name() string
	Enqueue(ctx context.Context, now time.Time) (queued int, err error)
}

// SourceFunc adapts a function to a Source.
func SourceFunc(name string, f func(ctx context.Context, now time.Time) (int, error)) Source {
	return funcSource{name: name, f: f}
}

type funcSource struct {
	name string
	f    func(context.Context, time.Time) (int, error)
}

func (s funcSource) Name() string { return s.name }
func (s funcSource) Enqueue(ctx context.Context, now time.Time) (int, error) {
	return s.f(ctx, now)
}

// ScheduleStore is the part of db.Queries the schedule needs.
type ScheduleStore interface {
	InsertJobAtIfNoneQueued(ctx context.Context, arg db.InsertJobAtIfNoneQueuedParams) (int64, error)
}

// Schedule runs the registered sources every ScheduleEvery. It is the handler of
// the backup_schedule job: each run queues the next one first (so a slow or
// failing source never ends the chain), then asks every source what is due.
type Schedule struct {
	Q   ScheduleStore
	Log *slog.Logger
	// Now is the clock (tests set it).
	Now func() time.Time

	mu      sync.Mutex
	sources []Source
}

// Register adds a source. Safe to call before the agent starts.
func (s *Schedule) Register(src Source) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sources = append(s.sources, src)
}

func (s *Schedule) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

// Start queues the first backup_schedule job unless one is already waiting. The
// agent calls it at start; after that the job requeues itself.
func (s *Schedule) Start(ctx context.Context) error {
	return s.queueNext(ctx, s.now())
}

func (s *Schedule) queueNext(ctx context.Context, at time.Time) error {
	payload, _ := json.Marshal(contracts.BackupSchedulePayload{})
	_, err := s.Q.InsertJobAtIfNoneQueued(ctx, db.InsertJobAtIfNoneQueuedParams{
		Type: string(contracts.JobBackupSchedule), Payload: payload, RunAfter: at,
	})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) { // no row: one is queued already
		return errors.New("queue the next backup schedule tick failed")
	}
	return nil
}

// Handle is the backup_schedule job. A failing source is logged (code only) and
// does not stop the others or the chain; the job fails only when the next tick
// could not be queued, so the queue retries it.
func (s *Schedule) Handle(ctx context.Context, _ db.Job) error {
	now := s.now()
	if err := s.queueNext(ctx, now.Add(ScheduleEvery)); err != nil {
		return err
	}
	s.Tick(ctx, now)
	return nil
}

// Tick asks every source once and returns how many jobs were queued.
func (s *Schedule) Tick(ctx context.Context, now time.Time) int {
	s.mu.Lock()
	sources := append([]Source(nil), s.sources...)
	s.mu.Unlock()
	total := 0
	for _, src := range sources {
		if ctx.Err() != nil {
			break
		}
		n, err := src.Enqueue(ctx, now)
		total += n
		if err != nil && s.Log != nil {
			s.Log.Warn("backup schedule source failed", "source", src.Name(), "code", CodeOf(err))
		}
	}
	return total
}

// LastSlot is the most recent daily slot (hour:minute UTC) at or before now.
func LastSlot(now time.Time, hour, minute int) time.Time {
	now = now.UTC()
	slot := time.Date(now.Year(), now.Month(), now.Day(), hour, minute, 0, 0, time.UTC)
	if slot.After(now) {
		slot = slot.AddDate(0, 0, -1)
	}
	return slot
}

// SlotOffset is a stable offset in [0, window) derived from id, so the same
// database always runs at the same place in the window and different ones
// spread out. Use LastSlot(now, h, m).Add(SlotOffset(id, w)) as that database's
// slot; if that is in the future, use the previous day's.
func SlotOffset(id string, window time.Duration) time.Duration {
	if window <= 0 {
		return 0
	}
	sum := sha256.Sum256([]byte(id))
	return time.Duration(binary.BigEndian.Uint64(sum[:8]) % uint64(window))
}

// DueSince is the shared "is a backup due" test: due when the most recent slot
// has passed and nothing finished (done or failed) at or after it. last is the
// time of the newest finished attempt, the zero Time for none.
func DueSince(now, slot, last time.Time) bool {
	return !now.Before(slot) && last.Before(slot)
}

// Retry rule for a failed scheduled backup: after a slot, if every attempt so
// far failed, try again an hour after the last failure, up to MaxAttempts
// attempts in all (the first plus two retries) until the next slot.
const (
	RetryEvery  = time.Hour
	MaxAttempts = 3
)

// Attempt is one scheduled try since a slot: when it last did anything (its
// finish time, or its start while running), whether it is still running, and
// whether it failed.
type Attempt struct {
	At      time.Time
	Running bool
	Failed  bool
}

// RetryDue is the shared "queue a scheduled backup now" test, a superset of
// DueSince: due once the slot has passed and no attempt exists since; with
// attempts, due only when all of them failed (none running, none succeeded),
// fewer than MaxAttempts were made, and RetryEvery has passed since the last
// failure. attempts are those started at or after the slot, any order.
func RetryDue(now, slot time.Time, attempts []Attempt) bool {
	if now.Before(slot) {
		return false
	}
	if len(attempts) == 0 {
		return true
	}
	var last time.Time
	for _, a := range attempts {
		if a.Running || !a.Failed {
			return false
		}
		if a.At.After(last) {
			last = a.At
		}
	}
	return len(attempts) < MaxAttempts && !now.Before(last.Add(RetryEvery))
}

// KindFor is the kind of a scheduled backup: weekly on Sunday (UTC), else daily.
func KindFor(now time.Time) contracts.BackupKind {
	if now.UTC().Weekday() == time.Sunday {
		return contracts.BackupWeekly
	}
	return contracts.BackupDaily
}
