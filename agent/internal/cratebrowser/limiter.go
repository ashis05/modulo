package cratebrowser

import (
	"context"
	"sync"
	"time"

	"github.com/google/uuid"
)

// Limits: 6 requests at once platform-wide, 3 per crate; one that cannot start within
// 5 seconds is answered "busy".
const (
	maxActive   = 6
	maxPerCrate = 3
	maxWait     = 5 * time.Second
)

type limiter struct {
	global chan struct{}
	perN   int
	wait   time.Duration
	mu     sync.Mutex
	per    map[uuid.UUID]chan struct{}
}

func newLimiter(global, per int, wait time.Duration) *limiter {
	return &limiter{global: make(chan struct{}, global), perN: per, wait: wait, per: map[uuid.UUID]chan struct{}{}}
}

func (l *limiter) slot(id uuid.UUID) chan struct{} {
	l.mu.Lock()
	defer l.mu.Unlock()
	c := l.per[id]
	if c == nil {
		c = make(chan struct{}, l.perN)
		l.per[id] = c
	}
	return c
}

func (l *limiter) acquire(ctx context.Context, crate uuid.UUID) (release func(), ok bool) {
	t := time.NewTimer(l.wait)
	defer t.Stop()
	per := l.slot(crate)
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
