package queue

import "time"

// Backoff is exponential retry delay with jitter.
type Backoff struct {
	Base time.Duration
	Cap  time.Duration
}

// DefaultBackoff is 15 s doubling to a 10 minute cap.
var DefaultBackoff = Backoff{Base: 15 * time.Second, Cap: 10 * time.Minute}

// Delay is the wait before attempt number attempt+1, after attempt failures
// (attempt starts at 1). The exponential value base * 2^(attempt-1) is
// capped, then jittered into [50%, 100%] of itself by jitter, a number in
// [0, 1). The result never exceeds Cap.
func (b Backoff) Delay(attempt int, jitter float64) time.Duration {
	if attempt < 1 {
		attempt = 1
	}
	d := b.Base
	for i := 1; i < attempt && d < b.Cap; i++ {
		d *= 2
	}
	if d > b.Cap {
		d = b.Cap
	}
	if jitter < 0 {
		jitter = 0
	}
	if jitter >= 1 {
		jitter = 0.999999
	}
	return time.Duration(float64(d) * (0.5 + 0.5*jitter))
}
