package tail

import (
	"sync"

	"github.com/ashis05/modulo/contracts"
)

// ring is the tail's line buffer: a fixed number of redacted lines. The Docker
// reader pushes into it and never waits for anything: when it is full the OLDEST
// line is dropped and counted (a "skipped N" mark is added to the next batch).
// The writer (the session loop) takes lines out in batches.
type ring struct {
	mu      sync.Mutex
	buf     []contracts.ObsLogLine
	start   int
	count   int
	skipped int
	batch   int
	// kick wakes the writer when a full batch is waiting (capacity 1, never blocks).
	kick chan struct{}
}

func newRing(max, batch int) *ring {
	return &ring{buf: make([]contracts.ObsLogLine, max), batch: batch, kick: make(chan struct{}, 1)}
}

func (r *ring) push(l contracts.ObsLogLine) {
	r.mu.Lock()
	if r.count == len(r.buf) {
		r.buf[r.start] = contracts.ObsLogLine{} // release the dropped line's text
		r.start = (r.start + 1) % len(r.buf)
		r.count--
		r.skipped++
	}
	r.buf[(r.start+r.count)%len(r.buf)] = l
	r.count++
	full := r.count >= r.batch
	r.mu.Unlock()
	if full {
		select {
		case r.kick <- struct{}{}:
		default:
		}
	}
}

// take removes up to n of the oldest lines and the count of lines dropped since
// the last take.
func (r *ring) take(n int) (lines []contracts.ObsLogLine, skipped int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	n = min(n, r.count)
	if n > 0 {
		lines = make([]contracts.ObsLogLine, n)
		for i := range lines {
			j := (r.start + i) % len(r.buf)
			lines[i] = r.buf[j]
			r.buf[j] = contracts.ObsLogLine{}
		}
		r.start = (r.start + n) % len(r.buf)
		r.count -= n
	}
	skipped, r.skipped = r.skipped, 0
	return lines, skipped
}

// addSkipped counts lines lost somewhere else (batches deleted before the
// browser read them).
func (r *ring) addSkipped(n int) {
	r.mu.Lock()
	r.skipped += n
	r.mu.Unlock()
}

func (r *ring) len() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.count
}

func (r *ring) pendingSkipped() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.skipped
}
