package tail

import (
	"testing"
	"time"

	"github.com/ashis05/modulo/agent/internal/dockerx"
)

func defaultGate(now func() time.Time) *gate {
	var o Options
	o.defaults()
	return newGate(now, o.RateLines, o.RateBurst, o.RateBytes, o.RateBytesBurst)
}

// The byte rate is 64 KiB/s, and the burst takes one whole joined line.
func TestGateDefaultsAndBurstFitOneMaxLine(t *testing.T) {
	var o Options
	o.defaults()
	if o.RateBytes != 64<<10 {
		t.Fatalf("RateBytes = %d", o.RateBytes)
	}
	if o.RateBytesBurst < dockerx.LogLineRawMax {
		t.Fatalf("burst %d is below the longest raw line %d", o.RateBytesBurst, dockerx.LogLineRawMax)
	}
}

// A line of the 256 KB cap is shown from a full bucket, the next one is counted
// as skipped, and a later one is shown again once the bucket has refilled: never stuck.
func TestGateMaxLineIsShownOrSkippedNeverStuck(t *testing.T) {
	now := time.Unix(1000, 0)
	g := defaultGate(func() time.Time { return now })
	if !g.allow(dockerx.LogLineRawMax) {
		t.Fatal("the first max line must pass from a full bucket")
	}
	if g.allow(dockerx.LogLineRawMax) {
		t.Fatal("a second max line right away must be skipped")
	}
	now = now.Add(2 * time.Second)
	if g.allow(dockerx.LogLineRawMax) {
		t.Fatal("2 s of refill (128 KiB) cannot pay for a whole max line")
	}
	now = now.Add(2 * time.Second)
	if !g.allow(dockerx.LogLineRawMax) {
		t.Fatal("after 4 s the bucket is full again")
	}
	// A line bigger than the burst is charged the burst: still not stuck.
	now = now.Add(time.Minute)
	if !g.allow(10 << 20) {
		t.Fatal("an oversized line must pass from a full bucket")
	}
}

// Small lines are taken at 64 KiB a second in the long run.
func TestGateByteRate(t *testing.T) {
	now := time.Unix(1000, 0)
	g := defaultGate(func() time.Time { return now })
	taken := 0
	for s := 0; s < 60; s++ {
		for i := 0; i < 100; i++ { // 100 lines of 4 KB a second offered
			if g.allow(4096) {
				taken += 4096
			}
		}
		now = now.Add(time.Second)
	}
	// 60 s at 64 KiB plus the 256 KiB burst.
	if max := 60*(64<<10) + (256 << 10); taken > max || taken < max-(64<<10) {
		t.Fatalf("took %d bytes in 60 s, want about %d", taken, max)
	}
}
