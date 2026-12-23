package deps

import (
	"testing"
	"time"
)

func TestGateExclusiveWaitsForSharedAndBlocksNewShared(t *testing.T) {
	g := &Gate{}
	release := g.Shared() // a build or deploy already running

	gcHas := make(chan struct{})
	gcDone := make(chan struct{})
	go func() {
		r := g.Exclusive()
		close(gcHas)
		<-gcDone
		r()
	}()

	select {
	case <-gcHas:
		t.Fatal("GC started while a build or deploy was running")
	case <-time.After(50 * time.Millisecond):
	}

	// GC is now waiting: a new deploy must not start ahead of it.
	newStarted := make(chan struct{})
	go func() { r := g.Shared(); close(newStarted); r() }()
	select {
	case <-newStarted:
		t.Fatal("a new deploy started while GC was waiting")
	case <-time.After(50 * time.Millisecond):
	}

	release() // the running one finishes
	select {
	case <-gcHas:
	case <-time.After(time.Second):
		t.Fatal("GC did not start after the running job finished")
	}
	select {
	case <-newStarted:
		t.Fatal("a new deploy started during GC")
	case <-time.After(50 * time.Millisecond):
	}

	close(gcDone) // GC finishes
	select {
	case <-newStarted:
	case <-time.After(time.Second):
		t.Fatal("the deploy did not start after GC")
	}
}

func TestGateNilIsNoop(t *testing.T) {
	var g *Gate
	g.Shared()()
	g.Exclusive()()
}
