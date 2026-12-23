package backup

import (
	"context"
	"sync"
	"time"

	"github.com/ashis05/modulo/contracts"
)

// Gate is a counting semaphore for work that must not overlap.
type Gate struct{ ch chan struct{} }

// NewGate allows n holders at once.
func NewGate(n int) *Gate { return &Gate{ch: make(chan struct{}, n)} }

// RunGate is the platform-wide "one backup at a time" gate. Every job that
// dumps something for a backup (a project database, Modulo's own state) holds it
// for the whole run.
var RunGate = NewGate(1)

// BusyWait is how long a backup waits for the gate before it ends "busy" and is
// rescheduled.
const BusyWait = 30 * time.Minute

// Acquire waits for a slot until ctx ends. The release function is safe to call
// more than once.
func (g *Gate) Acquire(ctx context.Context) (release func(), err error) {
	select {
	case g.ch <- struct{}{}:
		var once sync.Once
		return func() { once.Do(func() { <-g.ch }) }, nil
	case <-ctx.Done():
		return nil, mapErr(ctx, ctx.Err(), contracts.BackupErrInterrupted)
	}
}

// AcquireWithin is Acquire with a limit: after d it gives up with "busy".
func (g *Gate) AcquireWithin(ctx context.Context, d time.Duration) (func(), error) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case g.ch <- struct{}{}:
		var once sync.Once
		return func() { once.Do(func() { <-g.ch }) }, nil
	case <-ctx.Done():
		return nil, mapErr(ctx, ctx.Err(), contracts.BackupErrInterrupted)
	case <-t.C:
		return nil, fail(contracts.BackupErrBusy)
	}
}
