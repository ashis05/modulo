package tail

import (
	"sync"
	"time"
)

// gate limits how much raw output one tail takes in: a line rate and a byte rate,
// both token buckets. It sits in front of redaction, so a noisy app costs the
// agent no CPU beyond the gate's own few operations per dropped line. A line is
// taken only when BOTH buckets can pay for it; otherwise nothing is spent and the
// caller counts it as skipped.
//
// Why per tail: with Live open on an app that prints as fast as it can, an
// unthrottled tail redacts every line (0.35 to 0.98 ms per KB, measured at the
// worst-case env, the token patterns and the needle matcher together), seals and
// writes a batch every 50 lines, which is a core and megabytes a second to
// Postgres. With the defaults a tail takes at most 200 lines and 64 KiB a second
// (a burst of 300 lines and 256 KiB), so at most about 65 ms of CPU a second and
// 0.1 MB a second written.
//
// A joined line can be up to dockerx.LogLineRawMax (256 KiB). The byte burst is
// that size, so one such line passes from a full bucket and empties it; the next
// one is skipped (and counted) until the bucket has refilled, 4 seconds at the
// default rate. A line larger than the burst is charged the burst, so no line is
// ever too big to pass: it is shown or counted as skipped, never stuck.
// FirstScreenBytes is the raw text a tail takes for its first screen (the lines
// read back when it starts) without charging the gate: 1 MiB, so a tail's start
// costs at most about 1 s of redaction.
const FirstScreenBytes = 1 << 20

type gate struct {
	mu    sync.Mutex
	now   func() time.Time
	lines bucket
	bytes bucket
}

type bucket struct {
	rate, burst, tokens float64
	last                time.Time
}

func newGate(now func() time.Time, lineRate, lineBurst, byteRate, byteBurst int) *gate {
	t := now()
	return &gate{
		now:   now,
		lines: bucket{rate: float64(lineRate), burst: float64(lineBurst), tokens: float64(lineBurst), last: t},
		bytes: bucket{rate: float64(byteRate), burst: float64(byteBurst), tokens: float64(byteBurst), last: t},
	}
}

func (b *bucket) fill(t time.Time) {
	if d := t.Sub(b.last); d > 0 {
		b.tokens = min(b.burst, b.tokens+b.rate*d.Seconds())
		b.last = t
	}
}

// allow reports whether a raw line of n bytes may be taken. A line larger than
// the byte burst is charged the burst (it still empties the bucket).
func (g *gate) allow(n int) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	t := g.now()
	g.lines.fill(t)
	g.bytes.fill(t)
	cost := min(float64(n), g.bytes.burst)
	if g.lines.tokens < 1 || g.bytes.tokens < cost {
		return false
	}
	g.lines.tokens--
	g.bytes.tokens -= cost
	return true
}
