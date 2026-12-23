package queue

import (
	"errors"
	"testing"
	"time"
)

func TestBackoffDelay(t *testing.T) {
	b := DefaultBackoff // 15 s base, 10 min cap
	tests := []struct {
		name    string
		attempt int
		jitter  float64
		want    time.Duration
	}{
		{"attempt 1, no jitter", 1, 1 - 1e-12, 15 * time.Second},
		{"attempt 1, lowest jitter", 1, 0, 7500 * time.Millisecond},
		{"attempt 2", 2, 0.999999, 30 * time.Second},
		{"attempt 3", 3, 0.999999, 60 * time.Second},
		{"attempt 6", 6, 0.999999, 480 * time.Second},
		{"attempt 7 is capped", 7, 0.999999, 600 * time.Second},
		{"attempt 50 stays capped", 50, 0.999999, 600 * time.Second},
		{"attempt 0 counts as 1", 0, 0, 7500 * time.Millisecond},
		{"jitter over 1 is clamped", 1, 5, 15 * time.Second},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := b.Delay(tt.attempt, tt.jitter)
			if diff := (got - tt.want).Abs(); diff > 50*time.Millisecond {
				t.Fatalf("Delay(%d, %v) = %v, want %v", tt.attempt, tt.jitter, got, tt.want)
			}
			if got > b.Cap {
				t.Fatalf("delay %v exceeds the cap", got)
			}
		})
	}
}

func TestPermanent(t *testing.T) {
	base := errors.New("x")
	if IsPermanent(base) {
		t.Fatal("plain error is not permanent")
	}
	if !IsPermanent(Permanent(base)) || !errors.Is(Permanent(base), base) {
		t.Fatal("Permanent must wrap and stay unwrappable")
	}
}

func TestSlotType(t *testing.T) {
	for typ, want := range map[string]bool{"build": true, "prune_build_cache": true, "github_event": false, "noop": false} {
		if slotType(typ) != want {
			t.Errorf("slotType(%q) = %v", typ, !want)
		}
	}
}
