package tail

import (
	"testing"
	"time"

	"github.com/ashis05/modulo/agent/internal/deps"
)

// WaitAll returns at once with no tail running, waits for one that is, and gives
// up after its limit (shutdown must never hang on a stuck tail).
func TestWaitAll(t *testing.T) {
	m := New(deps.Deps{})
	t.Cleanup(m.stop)

	start := time.Now()
	if !WaitAll(2 * time.Second) {
		t.Fatal("WaitAll with no tail running must return true")
	}
	if time.Since(start) > 500*time.Millisecond {
		t.Fatalf("WaitAll with no tail took %s", time.Since(start))
	}

	m.wg.Add(1)
	if WaitAll(50 * time.Millisecond) {
		t.Fatal("WaitAll returned true while a tail was running")
	}
	go func() {
		time.Sleep(50 * time.Millisecond)
		m.wg.Done()
	}()
	if !WaitAll(2 * time.Second) {
		t.Fatal("WaitAll did not see the tail finish")
	}
}
