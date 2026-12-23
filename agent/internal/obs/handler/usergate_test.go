package handler

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ashis05/modulo/agent/internal/obs"
	"github.com/ashis05/modulo/contracts"
	"github.com/google/uuid"
)

func newGateHandler() *Handler {
	return &Handler{
		logsLim:    newLimiter(maxConcurrent, maxWaiters, 150*time.Millisecond),
		metricsLim: newLimiter(maxConcurrent, maxWaiters, 150*time.Millisecond),
		userLogs:   newUserGate(),
	}
}

// One member with two open log queries cannot hold both shared slots: the second
// waits for the first, outside the shared slots, and everyone else still gets in.
func TestOneMemberCannotHoldBothHistorySlots(t *testing.T) {
	h := newGateHandler()
	a, b := uuid.New(), uuid.New()
	var aRunning, aPeak atomic.Int32
	hold := make(chan struct{})
	started := make(chan struct{}, 4)
	workA := func() outcome {
		n := aRunning.Add(1)
		for {
			p := aPeak.Load()
			if n <= p || aPeak.CompareAndSwap(p, n) {
				break
			}
		}
		started <- struct{}{}
		<-hold
		aRunning.Add(-1)
		return outcome{status: obs.StatusDone}
	}
	var wg sync.WaitGroup
	results := make(chan outcome, 8)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); results <- h.guardedLogs(context.Background(), a, workA) }()
	}
	<-started // the first of A's queries runs; the second is waiting its turn

	// Another member's log query gets a slot at once: A holds only one.
	bDone := make(chan outcome, 1)
	go func() {
		bDone <- h.guardedLogs(context.Background(), b, func() outcome { return outcome{status: obs.StatusDone} })
	}()
	select {
	case oc := <-bDone:
		if oc.status != obs.StatusDone {
			t.Fatalf("member B got %+v", oc)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("member B was kept out by member A's two queries")
	}
	// The shared waiter places are untouched by A's waiting query, and a metrics
	// request is not starved.
	if h.logsLim.waiting.Load() != 0 {
		t.Fatalf("A's second query took a shared waiter place: %d", h.logsLim.waiting.Load())
	}
	if oc := h.guarded(context.Background(), h.metricsLim, func() outcome { return outcome{status: obs.StatusDone} }); oc.status != obs.StatusDone {
		t.Fatalf("metrics: %+v", oc)
	}
	if len(h.logsLim.slots) != 1 {
		t.Fatalf("shared log slots in use: %d, want 1 (A's running query)", len(h.logsLim.slots))
	}
	// A's first ends; the second then runs, still one at a time.
	hold <- struct{}{}
	<-started
	hold <- struct{}{}
	wg.Wait()
	close(results)
	for oc := range results {
		if oc.status != obs.StatusDone {
			t.Fatalf("A's query: %+v", oc)
		}
	}
	if aPeak.Load() != 1 {
		t.Fatalf("A ran %d at once", aPeak.Load())
	}
	if len(h.userLogs.m) != 0 {
		t.Fatal("the gate keeps an entry for a user with nothing running")
	}
}

func TestUserGateWaiterEndsWithItsContextAndIsBounded(t *testing.T) {
	g := newUserGate()
	u := uuid.New()
	rel, ok := g.acquire(context.Background(), u)
	if !ok {
		t.Fatal("first")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, ok := g.acquire(ctx, u); ok {
		t.Fatal("a waiter got through while the first ran")
	}
	// More than userWaiters waiting at once: busy at once.
	var wg sync.WaitGroup
	var refused atomic.Int32
	wctx, wcancel := context.WithCancel(context.Background())
	for i := 0; i < userWaiters+3; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, ok := g.acquire(wctx, u); !ok {
				refused.Add(1)
			}
		}()
	}
	time.Sleep(100 * time.Millisecond)
	if int(refused.Load()) < 3 {
		t.Fatalf("refused %d, want at least 3 of %d", refused.Load(), userWaiters+3)
	}
	wcancel()
	wg.Wait()
	rel()
	if len(g.m) != 0 {
		t.Fatal("entry kept")
	}
	_ = contracts.ObsErrBusy
}
