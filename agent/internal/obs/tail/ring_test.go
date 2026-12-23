package tail

import (
	"strconv"
	"testing"

	"github.com/ashis05/modulo/contracts"
)

func line(i int) contracts.ObsLogLine { return contracts.ObsLogLine{Text: "l" + strconv.Itoa(i)} }

func TestRingDropsTheOldestAndCountsThem(t *testing.T) {
	r := newRing(5, 50)
	for i := 0; i < 12; i++ {
		r.push(line(i))
	}
	got, skipped := r.take(50)
	if skipped != 7 || len(got) != 5 || got[0].Text != "l7" || got[4].Text != "l11" {
		t.Fatalf("skipped %d, lines %v", skipped, got)
	}
	if got, skipped = r.take(50); len(got) != 0 || skipped != 0 {
		t.Fatal("the ring must be empty and the count reset")
	}
	// It keeps working after it wrapped.
	for i := 0; i < 3; i++ {
		r.push(line(i))
	}
	if got, _ = r.take(2); len(got) != 2 || got[0].Text != "l0" || r.len() != 1 {
		t.Fatalf("%v %d", got, r.len())
	}
}

func TestRingKicksOnAFullBatchAndNeverBlocks(t *testing.T) {
	r := newRing(300, 3)
	for i := 0; i < 1000; i++ { // nobody reads kick: pushing must not block
		r.push(line(i))
	}
	select {
	case <-r.kick:
	default:
		t.Fatal("no kick for a full batch")
	}
	r.addSkipped(4)
	if r.pendingSkipped() != 700+4 {
		t.Fatalf("%d", r.pendingSkipped())
	}
}
