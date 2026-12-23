package tail

import (
	"context"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/ashis05/modulo/agent/internal/deps"
	"github.com/ashis05/modulo/agent/internal/dockerx"
)

// The first screen is not charged to the rate gate (the gate is empty here, so
// any charge would drop everything) but it is bounded in bytes.
func TestFirstScreenIsBoundedInBytesAndNotChargedToTheGate(t *testing.T) {
	fake := &dockerx.Fake{}
	base := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	var logs []dockerx.LogLine
	big := strings.Repeat("x", 200<<10)
	for i := 0; i < 8; i++ { // 8 x 200 KiB = 1.6 MiB
		logs = append(logs, dockerx.LogLine{TS: base.Add(time.Duration(i) * time.Second), Stream: "stdout", Text: big})
	}
	fake.SetRunning("c1", true)
	fake.SetLogs("c1", logs)
	m := &Manager{Docker: fake, Now: time.Now, d: deps.Deps{Log: slog.New(slog.DiscardHandler)}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s := &session{m: m, ctx: ctx, ring: newRing(300, 50), gate: newGate(time.Now, 1, 1, 1, 1)}
	s.gate.lines.tokens, s.gate.bytes.tokens = 0, 0 // the gate would refuse everything
	f := s.follow("c1", "aaaaaaaa", time.Time{}, 100)
	deadline := time.Now().Add(30 * time.Second) // generous: -race on a busy laptop is slow
	for s.ring.len()+s.ring.pendingSkipped() < 8 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	f.cancel()
	if got := s.ring.len(); got != 5 { // 5 x 200 KiB = 1000 KiB fits 1 MiB, the 6th does not
		t.Fatalf("lines taken %d, want 5", got)
	}
	if got := s.ring.pendingSkipped(); got != 3 {
		t.Fatalf("skipped %d, want 3", got)
	}
}
