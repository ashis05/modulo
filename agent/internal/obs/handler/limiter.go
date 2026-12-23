package handler

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
)

// limiter bounds how many requests of one kind run at the same time, from the
// moment they start loading values until the answer is built. The Loki and
// Prometheus clients limit only their HTTP calls; decoding, redaction and the
// raw lines of a page (up to 8 MB each) happen outside them, so without this a
// burst of history requests multiplies that memory (15 at once killed a 256 MiB
// agent). A request waits a short, bounded time for a slot and only a few may
// wait; the rest are told "busy" at once.
type limiter struct {
	slots   chan struct{}
	waiting atomic.Int32
	maxWait int32
	wait    time.Duration
}

func newLimiter(slots, maxWaiters int, wait time.Duration) *limiter {
	return &limiter{slots: make(chan struct{}, slots), maxWait: int32(maxWaiters), wait: wait}
}

// acquire returns a release function, or false when no slot came free in time,
// too many were already waiting, or ctx ended. A nil limiter never refuses.
func (l *limiter) acquire(ctx context.Context) (release func(), ok bool) {
	if l == nil {
		return func() {}, true
	}
	free := func() { <-l.slots }
	select {
	case l.slots <- struct{}{}:
		return free, true
	default:
	}
	if l.waiting.Add(1) > l.maxWait {
		l.waiting.Add(-1)
		return nil, false
	}
	defer l.waiting.Add(-1)
	t := time.NewTimer(l.wait)
	defer t.Stop()
	select {
	case l.slots <- struct{}{}:
		return free, true
	case <-t.C:
		return nil, false
	case <-ctx.Done():
		return nil, false
	}
}

// userGate lets one user run one history (logs) query at a time. The panel
// allows two open log queries per user; without this one member could hold both
// shared slots and everyone else would be told "busy". A user's second query
// waits HERE, outside the shared slots and the shared waiter places, until the
// first one ends (or its own context does); so a log scan by one user never
// takes a slot a metrics request or another member could use. At most
// userWaiters wait per user; more are refused as busy.
type userGate struct {
	mu sync.Mutex
	m  map[uuid.UUID]*userEntry
}

type userEntry struct {
	sem  chan struct{}
	refs int // running plus waiting
}

// userWaiters is how many of one user's queries may wait behind a running one.
const userWaiters = 2

func newUserGate() *userGate { return &userGate{m: map[uuid.UUID]*userEntry{}} }

// acquire returns a release function, or false when too many of this user's
// queries are already waiting or ctx ended. A nil gate never refuses.
func (g *userGate) acquire(ctx context.Context, user uuid.UUID) (release func(), ok bool) {
	if g == nil {
		return func() {}, true
	}
	g.mu.Lock()
	e := g.m[user]
	if e == nil {
		e = &userEntry{sem: make(chan struct{}, 1)}
		g.m[user] = e
	}
	if e.refs > userWaiters {
		g.mu.Unlock()
		return nil, false
	}
	e.refs++
	g.mu.Unlock()
	drop := func() {
		g.mu.Lock()
		if e.refs--; e.refs == 0 {
			delete(g.m, user)
		}
		g.mu.Unlock()
	}
	select {
	case e.sem <- struct{}{}:
		return func() { <-e.sem; drop() }, true
	case <-ctx.Done():
		drop()
		return nil, false
	}
}

// The handler's own numbers: two history requests and two metric requests at a
// time, four waiting at most, three seconds of waiting at most.
const (
	maxConcurrent = 2
	maxWaiters    = 4
	maxWait       = 3 * time.Second
)
