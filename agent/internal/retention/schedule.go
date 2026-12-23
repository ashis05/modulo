package retention

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/contracts"
	"github.com/jackc/pgx/v5"
)

// The weekly slot: Sunday 21:30 UTC.
const (
	slotWeekday = time.Sunday
	slotHour    = 21
	slotMinute  = 30
)

// LastSlot returns the most recent weekly slot at or before now.
func LastSlot(now time.Time) time.Time {
	now = now.UTC()
	slot := time.Date(now.Year(), now.Month(), now.Day(), slotHour, slotMinute, 0, 0, time.UTC)
	slot = slot.AddDate(0, 0, -((int(now.Weekday()) - int(slotWeekday) + 7) % 7))
	if slot.After(now) {
		slot = slot.AddDate(0, 0, -7)
	}
	return slot
}

// Scheduler is the part of db.Queries ScheduleOnce uses.
type Scheduler interface {
	InsertJobIfNoneSince(ctx context.Context, arg db.InsertJobIfNoneSinceParams) (int64, error)
}

// ScheduleOnce queues the weekly prune_registry job when the last slot has
// passed and no run has finished since it. Because the test is "nothing since
// the last slot", an agent that was down at the slot catches up at its next
// check, which also covers "the last run is over 8 days old". It reports
// whether it inserted a job.
func ScheduleOnce(ctx context.Context, q Scheduler, now time.Time) (bool, error) {
	_, err := q.InsertJobIfNoneSince(ctx, db.InsertJobIfNoneSinceParams{
		Type: string(contracts.JobPruneRegistry), Payload: []byte(`{}`), Since: LastSlot(now),
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("schedule registry prune: %w", err)
	}
	return true, nil
}
