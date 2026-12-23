package redact

import (
	"context"
	"errors"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestTrimPartialSuffixNeverCutsIntoAWholeValue(t *testing.T) {
	r := New([]string{"SECRETabcd", "dXXXXXXXX"})
	// "d" starts the second value, but it is also the last byte of a whole
	// secret: cutting it would leave "SECRETabc" showing.
	for _, in := range []string{"x SECRETabcd", "SECRETabcd"} {
		if got := r.TrimPartialSuffix(in); got != in {
			t.Fatalf("TrimPartialSuffix(%q) = %q: the whole value must stay for Redact to hide", in, got)
		}
		if out := r.Redact(r.TrimPartialSuffix(in)); strings.Contains(out, "SECRET") {
			t.Fatalf("leak: %q", out)
		}
	}
	// A real partial start after a whole match is still dropped.
	if got := r.TrimPartialSuffix("SECRETabcd then dXXX"); got != "SECRETabcd then " {
		t.Fatalf("got %q", got)
	}
	// A partial that is no part of any match is dropped as before.
	if got := r.TrimPartialSuffix("hello SECRETab"); got != "hello " {
		t.Fatalf("got %q", got)
	}
}

func TestSameValuesShareOneRedactor(t *testing.T) {
	vals := []string{"first-secret-value", "second-secret-value"}
	a, err := Build(vals)
	if err != nil {
		t.Fatal(err)
	}
	b, err := Build([]string{vals[1], vals[0]})
	if err != nil {
		t.Fatal(err)
	}
	if a != b {
		t.Fatal("the same value set built twice")
	}
	// Nothing new: the same redactor, nothing built.
	if c, _ := a.Extend([]string{vals[0]}); c != a {
		t.Fatal("Extend with known values built a new redactor")
	}
	small, _ := Build(vals[:1])
	if u, _ := a.Union(small); u != a {
		t.Fatal("Union with a subset built a new redactor")
	}
	if u, _ := small.Union(a); u != a {
		t.Fatal("Union with a superset built a new redactor")
	}
	// Something new: a new redactor that hides everything, and that is shared too.
	d, err := a.Extend([]string{"third-secret-value"})
	if err != nil || d == a {
		t.Fatal("Extend with a new value must build")
	}
	if e, _ := Build([]string{vals[0], vals[1], "third-secret-value"}); e != d {
		t.Fatal("the extended set is not shared with a fresh Build of the same set")
	}
	for _, v := range append(vals, "third-secret-value") {
		if out := d.Redact("x " + v + " y"); strings.Contains(out, v) {
			t.Fatalf("%q not hidden", v)
		}
	}
}

func TestCacheDoesNotKeepRedactorsAlive(t *testing.T) {
	vals := []string{strings.Repeat("unique-weak-test-value-", 20)}
	r, _ := Build(vals)
	k := keyOf(setOf(vals))
	if cacheGet(k) == nil {
		t.Fatal("not cached while in use")
	}
	r = nil
	_ = r
	for i := 0; i < 10 && cacheGet(k) != nil; i++ {
		runtime.GC()
		time.Sleep(10 * time.Millisecond)
	}
	if cacheGet(k) != nil {
		t.Fatal("the cache kept an unused redactor alive")
	}
}

func TestBuildWaiterCanBeCancelled(t *testing.T) {
	buildLock <- struct{}{} // another build is running
	released := false
	release := func() {
		if !released {
			released = true
			<-buildLock
		}
	}
	defer release()
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := BuildContext(ctx, []string{"waiter-secret-value-xyz"})
	if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) > time.Second {
		t.Fatalf("err %v after %v", err, time.Since(start))
	}
}

func TestOneBuildAtATime(t *testing.T) {
	var running, peak int32
	var mu sync.Mutex
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = shared(context.Background(), [32]byte{byte(i + 1)}, func() (*Redactor, error) {
				mu.Lock()
				running++
				if running > peak {
					peak = running
				}
				mu.Unlock()
				time.Sleep(5 * time.Millisecond)
				mu.Lock()
				running--
				mu.Unlock()
				return &Redactor{}, nil
			})
		}()
	}
	wg.Wait()
	if peak != 1 {
		t.Fatalf("%d builds ran at once", peak)
	}
}
