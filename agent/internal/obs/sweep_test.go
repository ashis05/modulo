package obs

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/ashis05/modulo/agent/internal/db"
)

// recorder is a SweepStore that records the cut-off each rule was given.
type recorder struct {
	calls []string
	at    map[string]time.Time
	tail  db.EndStaleObsTailsParams
	err   map[string]error
	// jobBatches, when set, is what each DeleteOldObsJobs call returns.
	jobBatches []int64
}

func (r *recorder) rec(name string, t time.Time) (int64, error) {
	r.calls = append(r.calls, name)
	if r.at == nil {
		r.at = map[string]time.Time{}
	}
	r.at[name] = t
	return 1, r.err[name]
}
func (r *recorder) EndRunningObsRequestsAtStart(_ context.Context, at time.Time) (int64, error) {
	return r.rec("start", at)
}
func (r *recorder) EndStaleObsTails(_ context.Context, a db.EndStaleObsTailsParams) (int64, error) {
	r.tail = a
	return r.rec("tails", a.At)
}
func (r *recorder) DeleteExpiredObsResults(_ context.Context, at time.Time) (int64, error) {
	return r.rec("results", at)
}
func (r *recorder) NullStaleObsInputs(_ context.Context, b time.Time) (int64, error) {
	return r.rec("inputs", b)
}
func (r *recorder) DeleteOldObsRequests(_ context.Context, b time.Time) (int64, error) {
	return r.rec("requests", b)
}
func (r *recorder) NullOldRuntimeEventLines(_ context.Context, b time.Time) (int64, error) {
	return r.rec("lines", b)
}
func (r *recorder) DeleteOldRuntimeEvents(_ context.Context, b time.Time) (int64, error) {
	return r.rec("events", b)
}

func (r *recorder) DeleteOldObsJobs(_ context.Context, b time.Time) (int64, error) {
	if r.jobBatches != nil {
		n := r.jobBatches[0]
		r.jobBatches = r.jobBatches[1:]
		r.calls = append(r.calls, "jobs")
		return n, nil
	}
	return r.rec("jobs", b)
}

func TestSweepOnceUsesTheRightCutoffs(t *testing.T) {
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	r := &recorder{}
	c, err := SweepOnce(context.Background(), r, now)
	if err != nil {
		t.Fatal(err)
	}
	if c.Tails != 1 || c.Results != 1 || c.Inputs != 1 || c.Lines != 1 || c.Events != 1 || c.Requests != 1 || c.Jobs != 1 {
		t.Fatalf("%+v", c)
	}
	want := map[string]time.Time{
		"tails":    now,
		"results":  now,
		"inputs":   now.Add(-10 * time.Minute),
		"lines":    now.Add(-30 * 24 * time.Hour),
		"events":   now.Add(-90 * 24 * time.Hour),
		"requests": now.Add(-30 * 24 * time.Hour),
		"jobs":     now.Add(-24 * time.Hour),
	}
	for k, w := range want {
		if !r.at[k].Equal(w) {
			t.Errorf("%s: cut-off %s, want %s", k, r.at[k], w)
		}
	}
	if !r.tail.Stale.Equal(now.Add(-30*time.Second)) || !r.tail.TooOld.Equal(now.Add(-30*time.Minute)) {
		t.Errorf("tail cut-offs: %+v", r.tail)
	}
	if len(r.calls) != 7 {
		t.Errorf("rules run: %v", r.calls)
	}
}

func TestSweepOnceStopsOnTheFirstError(t *testing.T) {
	r := &recorder{err: map[string]error{"results": errors.New("boom")}}
	if _, err := SweepOnce(context.Background(), r, time.Now()); err == nil {
		t.Fatal("want an error")
	}
	for _, c := range r.calls {
		if c == "requests" || c == "events" {
			t.Fatalf("ran %s after a failure", c)
		}
	}
}

func TestSweepOnceDeletesJobsInBoundedBatches(t *testing.T) {
	// Full batches repeat, a short one stops.
	r := &recorder{jobBatches: []int64{JobBatch, JobBatch, 5}}
	c, err := SweepOnce(context.Background(), r, time.Now())
	if err != nil || c.Jobs != 2*JobBatch+5 {
		t.Fatalf("%+v %v", c, err)
	}
	// Never more than MaxJobBatches in one pass, even if every batch is full.
	full := make([]int64, MaxJobBatches+5)
	for i := range full {
		full[i] = JobBatch
	}
	r = &recorder{jobBatches: full}
	if _, err := SweepOnce(context.Background(), r, time.Now()); err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, c := range r.calls {
		if c == "jobs" {
			n++
		}
	}
	if n != MaxJobBatches {
		t.Fatalf("job batches in one pass: %d, want %d", n, MaxJobBatches)
	}
}
