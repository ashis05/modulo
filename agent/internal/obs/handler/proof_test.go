package handler

import (
	"context"
	"fmt"
	"os"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ashis05/modulo/agent/internal/obs"
	"github.com/ashis05/modulo/agent/internal/obs/query"
	"github.com/ashis05/modulo/agent/internal/obs/rawredact"
	"github.com/ashis05/modulo/agent/internal/obs/redact"
	"github.com/ashis05/modulo/agent/internal/obs/search"
)

// worstEnv is the worst legal env for the redactor: 43 KB (a 32 KB and an 11 KB
// value, both within the panel's limits) of the characters whose JSON, HTML and
// URL forms are all long (<>&/"), which fills the 1 MiB needle cap. seed makes
// every target's values differ, so no two redactors are shared.
func worstEnv(seed int) []string {
	alphabet := []byte(`<>&/"`)
	mk := func(n int) string {
		b := make([]byte, n)
		x := uint32(seed)*2654435761 + 12345
		for i := range b {
			x = x*1664525 + 1013904223
			b[i] = alphabet[(x>>16)%uint32(len(alphabet))]
		}
		return string(b)
	}
	return []string{mk(32 << 10), mk(11 << 10)}
}

// TestProofMemoryUnderLoad is the memory proof. It does nothing unless
// OBS_LOAD_PROOF=1; run it inside a container with --memory 512m --memory-swap 512m
// --cpus 1.5 and GOMEMLIMIT=200MiB. It runs 30
// concurrent history queries (under the handler's limiter, each with its own
// redactor built from the worst legal env) and 10 tails, each with its own
// worst-case redactor, redacting noisy 256 KB raw lines. Every few seconds ALL
// tails "restart their container": a reload that brings nothing new, then one
// that brings a new value for every tail at once (the build lock serialises
// them). It then prints the peak the cgroup saw.
func TestProofMemoryUnderLoad(t *testing.T) {
	if os.Getenv("OBS_LOAD_PROOF") != "1" {
		t.Skip("proof run only (OBS_LOAD_PROOF=1)")
	}
	vals := worstEnv
	noisy := func(n int) string {
		return strings.Repeat(fmt.Sprintf("GET /api/items?id=%d token=abcdef0123456789 ", n), n/40+1)[:n]
	}
	t0 := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	var lines []obs.RawLine
	for i := 0; i < 6000; i++ {
		lines = append(lines, obs.RawLine{TS: t0.Add(time.Duration(i) * time.Millisecond), Container: name, Stream: "stdout", Text: noisy(4096)})
	}
	store := &obs.FakeLogStore{Lines: lines}
	rng := query.Range{Start: t0.Add(-2 * time.Hour), End: t0.Add(time.Hour)}
	sel := selection(t, rng)
	lim := Limits{PageLines: 2000, ResultMax: 1 << 20, ScanLines: 40000, ScanTime: 10 * time.Second, LokiPage: 2000}
	h := &Handler{logsLim: newLimiter(maxConcurrent, maxWaiters, 3*time.Second)}

	var maxAnon, maxFile atomic.Int64
	stopSample := make(chan struct{})
	go func() {
		for {
			if b, err := os.ReadFile("/sys/fs/cgroup/memory.stat"); err == nil {
				for _, l := range strings.Split(string(b), "\n") {
					var k string
					var n int64
					if _, err := fmt.Sscanf(l, "%s %d", &k, &n); err != nil {
						continue
					}
					m := &maxAnon
					if k == "file" {
						m = &maxFile
					} else if k != "anon" {
						continue
					}
					if n > m.Load() {
						m.Store(n)
					}
				}
			}
			select {
			case <-stopSample:
				return
			case <-time.After(50 * time.Millisecond):
			}
		}
	}()
	var done, busy atomic.Int32
	var worst atomic.Int64
	deadline := time.Now().Add(20 * time.Second)
	var wg sync.WaitGroup
	for q := 0; q < 30; q++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for time.Now().Before(deadline) {
				oc := h.guarded(context.Background(), h.logsLim, func() outcome {
					red, err := redact.BuildContext(context.Background(), vals(q+1))
					if err != nil {
						t.Error(err)
						return outcome{}
					}
					begun := time.Now()
					res, err := scan(context.Background(), scanRequest{Store: store, Sel: sel, Red: red, Matcher: search.All(), Range: rng, Now: time.Now, Limits: lim})
					if err != nil {
						t.Error(err)
					}
					scanned := len(res.Lines)
					if scanned > 0 {
						per := time.Since(begun).Nanoseconds() / int64(scanned)
						for {
							w := worst.Load()
							if per <= w || worst.CompareAndSwap(w, per) {
								break
							}
						}
					}
					return outcome{status: obs.StatusDone}
				})
				if oc.status == obs.StatusDone {
					done.Add(1)
				} else {
					busy.Add(1)
					time.Sleep(50 * time.Millisecond)
				}
			}
		}()
	}
	var tailed, reloads, rebuilt atomic.Int64
	for k := 0; k < 10; k++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			own := vals(1000 + k)
			red, err := redact.BuildContext(context.Background(), own)
			if err != nil {
				t.Error(err)
				return
			}
			raw := noisy(256 << 10)
			next := time.Now().Add(2 * time.Second)
			n := 0
			for time.Now().Before(deadline) {
				_ = rawredact.Line(red, raw, true)
				tailed.Add(1)
				if time.Now().After(next) { // the container restarted: reload
					n++
					extra := []string(nil)
					if n%3 == 0 { // every third restart the env changed
						extra = []string{fmt.Sprintf("new-env-value-%d-%d-<>&/\"-%d", k, n, n)}
					}
					cctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
					nr, err := red.ExtendContext(cctx, append(append([]string(nil), own...), extra...))
					cancel()
					if err != nil {
						t.Error(err)
						return
					}
					reloads.Add(1)
					if nr != red {
						rebuilt.Add(1)
						red = nr
						own = append(own, extra...)
					}
					next = time.Now().Add(2 * time.Second)
				}
				time.Sleep(250 * time.Millisecond) // one batch each 250 ms, the tail's limit
			}
		}()
	}
	wg.Wait()
	close(stopSample)
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	peak, _ := os.ReadFile("/sys/fs/cgroup/memory.peak")
	probe, _ := redact.Build(vals(0))
	t.Logf("PROOF reloads=%d (of which rebuilt: %d)", reloads.Load(), rebuilt.Load())
	nv, ib, nb := probe.Size()
	t.Logf("PROOF redactor: %d values, %d KB input, %d KB needles; peak anon=%d MB, peak file cache=%d MB", nv, ib>>10, nb>>10, maxAnon.Load()>>20, maxFile.Load()>>20)
	t.Logf("PROOF queries done=%d busy=%d, tail lines=%d, worst time per scanned line=%d us, Go HeapSys=%d MiB Sys=%d MiB, cgroup memory.peak=%s",
		done.Load(), busy.Load(), tailed.Load(), worst.Load()/1000, ms.HeapSys>>20, ms.Sys>>20, strings.TrimSpace(string(peak)))
}
