package deps

import "sync"

// Gate keeps registry garbage collection away from everything that uses the
// registry. Builds push to it and deploys pull from it, so both hold the
// gate shared for their whole run. GC (prune_registry) holds it exclusively:
// it waits for the builds and deploys already running, and while it waits
// (and runs) no new build or deploy gets past the gate. This is sync.RWMutex
// semantics: a pending Lock blocks new RLocks.
//
// The zero value is ready to use, and a nil *Gate is a no-op (tests).
type Gate struct{ mu sync.RWMutex }

// Shared takes the gate for a build or deploy. Call the result when done.
func (g *Gate) Shared() (release func()) {
	if g == nil {
		return func() {}
	}
	g.mu.RLock()
	return g.mu.RUnlock
}

// Exclusive takes the gate for registry GC. Call the result when done.
func (g *Gate) Exclusive() (release func()) {
	if g == nil {
		return func() {}
	}
	g.mu.Lock()
	return g.mu.Unlock
}
