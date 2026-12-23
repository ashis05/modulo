package handler

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ashis05/modulo/agent/internal/obs"
	"github.com/ashis05/modulo/contracts"
)

// The whole request, not just the HTTP call, runs under a limit.
func TestFifteenAtOnceNeverRunMoreThanTwo(t *testing.T) {
	h := &Handler{logsLim: newLimiter(maxConcurrent, maxWaiters, 150*time.Millisecond)}
	var running, peak, done atomic.Int32
	var busy, finished atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 15; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			oc := h.guarded(context.Background(), h.logsLim, func() outcome {
				n := running.Add(1)
				for {
					p := peak.Load()
					if n <= p || peak.CompareAndSwap(p, n) {
						break
					}
				}
				time.Sleep(60 * time.Millisecond)
				running.Add(-1)
				done.Add(1)
				return outcome{status: obs.StatusDone}
			})
			if oc.status == obs.StatusRefused && oc.code == contracts.ObsErrBusy {
				busy.Add(1)
			} else {
				finished.Add(1)
			}
		}()
	}
	wg.Wait()
	if peak.Load() > int32(maxConcurrent) {
		t.Fatalf("%d ran at the same time", peak.Load())
	}
	if finished.Load() < 2 || busy.Load() < 15-int32(maxConcurrent+maxWaiters)-int32(maxConcurrent) {
		t.Fatalf("finished %d, busy %d", finished.Load(), busy.Load())
	}
	if finished.Load()+busy.Load() != 15 || done.Load() != finished.Load() {
		t.Fatalf("finished %d busy %d done %d", finished.Load(), busy.Load(), done.Load())
	}
}

func TestWaitingIsBoundedAndAFreedSlotIsReused(t *testing.T) {
	l := newLimiter(1, 1, 100*time.Millisecond)
	rel, ok := l.acquire(context.Background())
	if !ok {
		t.Fatal("first")
	}
	// One waiter is allowed; it times out. A second one is refused at once.
	got := make(chan bool, 1)
	go func() { _, ok := l.acquire(context.Background()); got <- ok }()
	time.Sleep(20 * time.Millisecond)
	start := time.Now()
	if _, ok := l.acquire(context.Background()); ok || time.Since(start) > 50*time.Millisecond {
		t.Fatalf("the second waiter must be refused at once (ok=%v after %s)", ok, time.Since(start))
	}
	if <-got {
		t.Fatal("the first waiter should have timed out")
	}
	rel()
	if r2, ok := l.acquire(context.Background()); !ok {
		t.Fatal("a freed slot must be reusable")
	} else {
		r2()
	}
	// A context that ends frees a waiter.
	rel, _ = l.acquire(context.Background())
	ctx, cancel := context.WithCancel(context.Background())
	go func() { time.Sleep(10 * time.Millisecond); cancel() }()
	if _, ok := l.acquire(ctx); ok {
		t.Fatal("cancelled")
	}
	rel()
	var nilLim *limiter
	if r, ok := nilLim.acquire(context.Background()); !ok {
		t.Fatal("a nil limiter never refuses")
	} else {
		r()
	}
}
