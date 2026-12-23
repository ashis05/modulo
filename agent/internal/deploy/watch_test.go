package deploy

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ashis05/modulo/agent/internal/dockerx"
)

func quiet() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func startWatch(t *testing.T, f *dockerx.Fake, trig func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		WatchContainerStarts(ctx, f, "tr", trig, quiet(), WatchOptions{Debounce: 40 * time.Millisecond, MinBackoff: 10 * time.Millisecond, MaxBackoff: 20 * time.Millisecond})
		close(done)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Error("watcher did not stop")
		}
	})
	waitFor(t, func() bool { return len(f.CallsTo("WatchStarts")) >= 1 })
}

func waitFor(t *testing.T, ok func() bool) {
	t.Helper()
	for i := 0; i < 400; i++ {
		if ok() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("condition not met in time")
}

func TestWatchDebouncesAndIgnoresOtherContainers(t *testing.T) {
	f := &dockerx.Fake{}
	var n atomic.Int32
	startWatch(t, f, func() { n.Add(1) })
	f.EmitStart("other")
	f.EmitStart("tr")
	f.EmitStart("tr")
	f.EmitStart("tr")
	waitFor(t, func() bool { return n.Load() == 1 })
	time.Sleep(120 * time.Millisecond)
	if got := n.Load(); got != 1 {
		t.Fatalf("burst gave %d triggers, want 1", got)
	}
	f.EmitStart("tr")
	waitFor(t, func() bool { return n.Load() == 2 })
}

func TestWatchResubscribesAfterError(t *testing.T) {
	f := &dockerx.Fake{}
	var n atomic.Int32
	startWatch(t, f, func() { n.Add(1) })
	f.BreakWatches(errors.New("boom"))
	// resubscribe, with one trigger for the possible gap
	waitFor(t, func() bool { return len(f.CallsTo("WatchStarts")) == 2 && n.Load() == 1 })
	f.EmitStart("tr")
	waitFor(t, func() bool { return n.Load() == 2 })
}

func TestWatchKeepsRetryingWhenSubscribeFails(t *testing.T) {
	f := &dockerx.Fake{Fail: map[string]error{"WatchStarts": errors.New("daemon down")}}
	var n atomic.Int32
	startWatch(t, f, func() { n.Add(1) })
	waitFor(t, func() bool { return len(f.CallsTo("WatchStarts")) >= 3 })
	// each resubscribe triggers once, for a start missed in the gap
	waitFor(t, func() bool { return n.Load() >= 2 })
}

func TestWatchStopsOnContextCancel(t *testing.T) {
	f := &dockerx.Fake{}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { WatchContainerStarts(ctx, f, "tr", func() {}, quiet(), WatchOptions{}); close(done) }()
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("did not stop")
	}
}
