//go:build integration

package dockerx_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/ashis05/modulo/agent/internal/dockerx"
)

// failAfter is a writer that fails once n bytes have gone through it.
type failAfter struct {
	n   int
	got int
}

var errSink = errors.New("sink closed")

func (w *failAfter) Write(p []byte) (int, error) {
	w.got += len(p)
	if w.got > w.n {
		return 0, errSink
	}
	return len(p), nil
}

// RunOneShotStream against the real daemon. The helper image is
// the one the volume and exec tests already use.
func TestRunOneShotStream(t *testing.T) {
	p := newVolTest(t)
	ctx := context.Background()
	if _, _, err := p.d.RunOneOff(ctx, p.spec("s-warm", "true")); err != nil {
		t.Fatal(err)
	}

	t.Run("streams stdin to stdout and returns the exit code", func(t *testing.T) {
		in := bytes.Repeat([]byte("0123456789abcdef"), 1<<17) // 2 MiB
		var out bytes.Buffer
		code, err := p.d.RunOneShotStream(ctx, p.spec("s-echo", "sh", "-c", "cat; echo err >&2; exit 4"), bytes.NewReader(in), &out, 30*time.Second)
		if err != nil || code != 4 || !bytes.Equal(out.Bytes(), in) {
			t.Fatalf("len=%d code=%d err=%v", out.Len(), code, err)
		}
	})
	t.Run("output larger than any buffer", func(t *testing.T) {
		var n countWriter
		code, err := p.d.RunOneShotStream(ctx, p.spec("s-big", "sh", "-c", "head -c 67108864 /dev/zero"), nil, &n, 60*time.Second)
		if err != nil || code != 0 || n.n != 64<<20 {
			t.Fatalf("n=%d code=%d err=%v", n.n, code, err)
		}
	})
	t.Run("a failing writer kills the container", func(t *testing.T) {
		start := time.Now()
		_, err := p.d.RunOneShotStream(ctx, p.spec("s-yes", "yes"), nil, &failAfter{n: 1 << 20}, 60*time.Second)
		if !errors.Is(err, dockerx.ErrOneShotWrite) || !errors.Is(err, errSink) || time.Since(start) > 15*time.Second {
			t.Fatalf("err=%v after %v", err, time.Since(start))
		}
	})
	t.Run("deadline", func(t *testing.T) {
		start := time.Now()
		_, err := p.d.RunOneShotStream(ctx, p.spec("s-sleep", "sleep", "60"), nil, io.Discard, 800*time.Millisecond)
		if !errors.Is(err, dockerx.ErrOneShotDeadline) || time.Since(start) > 15*time.Second {
			t.Fatalf("err=%v after %v", err, time.Since(start))
		}
	})
	t.Run("cancel while the stdin reader blocks", func(t *testing.T) {
		pr, pw := io.Pipe()
		defer pw.Close()
		cctx, cancel := context.WithCancel(ctx)
		go func() { time.Sleep(500 * time.Millisecond); cancel() }()
		start := time.Now()
		_, err := p.d.RunOneShotStream(cctx, p.spec("s-cancel", "cat"), pr, io.Discard, 60*time.Second)
		if !errors.Is(err, context.Canceled) || time.Since(start) > 15*time.Second {
			t.Fatalf("err=%v after %v", err, time.Since(start))
		}
	})
	t.Run("errors carry no env or stdin", func(t *testing.T) {
		sp := p.spec("s-badimg", "true")
		sp.Image = "voltest-no-such-image:0"
		sp.Env = []string{"K=env-SECRET-value"}
		_, err := p.d.RunOneShotStream(ctx, sp, strings.NewReader("stdin-SECRET"), io.Discard, 10*time.Second)
		if err == nil || strings.Contains(err.Error(), "env-SECRET-value") || strings.Contains(err.Error(), "stdin-SECRET") {
			t.Fatalf("err = %v", err)
		}
		if !errors.Is(err, dockerx.ErrOneShotNotStarted) {
			t.Fatalf("want not started: %v", err)
		}
	})
	t.Run("zero deadline is refused", func(t *testing.T) {
		if _, err := p.d.RunOneShotStream(ctx, p.spec("s-zero", "true"), nil, io.Discard, 0); err == nil {
			t.Fatal("want error")
		}
	})
	p.waitNoLeftovers(t)
}

// Entrypoint replaces the image's ENTRYPOINT, and
// RunOneShotStreamBoth keeps stderr on its own writer.
func TestRunOneShotStreamBothAndEntrypoint(t *testing.T) {
	p := newVolTest(t)
	ctx := context.Background()
	tag := "modulo-entrypoint-test-" + p.run
	build := exec.Command("docker", "build", "-q", "-t", tag, "-")
	build.Stdin = strings.NewReader("FROM " + busybox + "\nENTRYPOINT [\"echo\"]\n")
	if out, err := build.CombinedOutput(); err != nil {
		t.Skip("cannot build a test image:", err, string(out))
	}
	t.Cleanup(func() { _ = exec.Command("docker", "rmi", "-f", tag).Run() })

	t.Run("without Entrypoint the command is appended to the image entrypoint", func(t *testing.T) {
		sp := p.spec("e-img", "/bin/sh", "-c", "echo hi")
		sp.Image = tag
		var out bytes.Buffer
		code, err := p.d.RunOneShotStream(ctx, sp, nil, &out, 30*time.Second)
		if err != nil || code != 0 || !strings.Contains(out.String(), "/bin/sh -c echo hi") {
			t.Fatalf("out=%q code=%d err=%v", out.String(), code, err)
		}
	})
	t.Run("Entrypoint replaces it; stdout and stderr are separate", func(t *testing.T) {
		sp := p.spec("e-repl", "echo out; echo err >&2; exit 3")
		sp.Image = tag
		sp.Entrypoint = []string{"/bin/sh", "-c"}
		var out, errb bytes.Buffer
		code, err := p.d.RunOneShotStreamBoth(ctx, sp, nil, &out, &errb, 30*time.Second)
		if err != nil || code != 3 || out.String() != "out\n" || errb.String() != "err\n" {
			t.Fatalf("out=%q err=%q code=%d err=%v", out.String(), errb.String(), code, err)
		}
	})
	p.waitNoLeftovers(t)
}

type countWriter struct{ n int }

func (w *countWriter) Write(p []byte) (int, error) { w.n += len(p); return len(p), nil }
