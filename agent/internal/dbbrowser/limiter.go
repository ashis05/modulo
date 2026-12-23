package dbbrowser

import (
	"context"
	"sync"
	"time"

	"github.com/google/uuid"
)

// Platform-wide limits: 3 helpers at once, 1 per database, and a queued
// request waits at most 5 s before it is answered "busy".
const (
	maxHelpers = 3
	maxWait    = 5 * time.Second
)

type limiter struct {
	global chan struct{}
	wait   time.Duration
	mu     sync.Mutex
	per    map[uuid.UUID]chan struct{}
}

func newLimiter(global int, wait time.Duration) *limiter {
	return &limiter{global: make(chan struct{}, global), wait: wait, per: map[uuid.UUID]chan struct{}{}}
}

func (l *limiter) slot(db uuid.UUID) chan struct{} {
	l.mu.Lock()
	defer l.mu.Unlock()
	c := l.per[db]
	if c == nil {
		c = make(chan struct{}, 1)
		l.per[db] = c
	}
	return c
}

// acquire takes the per-database slot and then a global one, waiting at most
// l.wait for both together. ok is false on timeout or when ctx ends.
func (l *limiter) acquire(ctx context.Context, db uuid.UUID) (release func(), ok bool) {
	t := time.NewTimer(l.wait)
	defer t.Stop()
	per := l.slot(db)
	select {
	case per <- struct{}{}:
	case <-t.C:
		return nil, false
	case <-ctx.Done():
		return nil, false
	}
	select {
	case l.global <- struct{}{}:
	case <-t.C:
		<-per
		return nil, false
	case <-ctx.Done():
		<-per
		return nil, false
	}
	return func() { <-l.global; <-per }, true
}
