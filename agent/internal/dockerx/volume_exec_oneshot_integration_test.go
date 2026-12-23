//go:build integration

package dockerx_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os/exec"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/ashis05/modulo/agent/internal/config"
	"github.com/ashis05/modulo/agent/internal/dockerx"
	"github.com/google/uuid"
)

// Volumes, exec, health mapping and the one-shot runner,
// against the real local daemon. Every object is named voltest-<run> and carries
// the label modulo.voltest=<run>; cleanup removes only those.

type volTest struct {
	d    *dockerx.Client
	run  string
	vols []string
}

func newVolTest(t *testing.T) *volTest {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	d, err := dockerx.New()
	if err != nil {
		t.Skip("no docker client:", err)
	}
	if err := d.Ping(ctx); err != nil {
		t.Skip("no docker daemon:", err)
	}
	if err := d.PullImage(ctx, busybox, dockerx.PullAuth{Password: config.NewSecret("")}); err != nil {
		t.Skip("cannot pull busybox:", err)
	}
	p := &volTest{d: d, run: uuid.NewString()[:8]}
	t.Cleanup(func() {
		bg := context.Background()
		list, _ := d.ListByLabel(bg, map[string]string{"modulo.voltest": p.run})
		for _, c := range list {
			_ = d.RemoveKeepVolumes(bg, c.Name)
		}
		for _, v := range p.vols { // after the containers, which may still use them
			_ = exec.Command("docker", "volume", "rm", "-f", v).Run()
		}
		_ = d.Close()
	})
	return p
}

func (p *volTest) name(s string) string { return "voltest-" + p.run + "-" + s }

func (p *volTest) spec(s string, cmd ...string) dockerx.ContainerSpec {
	sp := hardened(p.name(s), busybox, "none")
	sp.AutoRemove = false
	sp.Cmd = cmd
	sp.Labels = map[string]string{"modulo.voltest": p.run}
	return sp
}

func (p *volTest) leftovers(t *testing.T) []string {
	t.Helper()
	list, err := p.d.ListByLabel(context.Background(), map[string]string{"modulo.voltest": p.run})
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, c := range list {
		names = append(names, c.Name)
	}
	return names
}

// waitNoLeftovers polls for a bounded time before failing on leftover
// containers: a run cut off by its deadline may still be removed by the daemon
// a moment after the call returned.
func (p *volTest) waitNoLeftovers(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for {
		left := p.leftovers(t)
		if len(left) == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("leftover containers: %v", left)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func (p *volTest) volume(t *testing.T, s string, labels map[string]string) string {
	t.Helper()
	n := p.name(s)
	if err := p.d.EnsureVolume(context.Background(), n, labels); err != nil {
		t.Fatal(err)
	}
	p.vols = append(p.vols, n)
	return n
}

// settle waits for the goroutine count to drop back to at most want.
func settle(t *testing.T, want int) {
	t.Helper()
	var n int
	for i := 0; i < 100; i++ {
		if n = runtime.NumGoroutine(); n <= want {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	buf := make([]byte, 1<<16)
	buf = buf[:runtime.Stack(buf, true)]
	t.Fatalf("goroutines: %d, want at most %d\n%s", n, want, buf)
}

func TestVolumes(t *testing.T) {
	p := newVolTest(t)
	ctx := context.Background()
	lbl := map[string]string{"modulo.database": "db1", "modulo.voltest": p.run}
	v := p.volume(t, "vol", lbl)
	if ok, err := p.d.VolumeExists(ctx, v); err != nil || !ok {
		t.Fatalf("exists = %v, %v", ok, err)
	}
	if err := p.d.EnsureVolume(ctx, v, lbl); err != nil {
		t.Fatalf("second ensure: %v", err)
	}
	plain := p.volume(t, "plain", map[string]string{"modulo.voltest": p.run})

	// RemoveVolume refuses a volume without the required label, and an empty requirement.
	if err := p.d.RemoveVolume(ctx, plain, map[string]string{"modulo.database": ""}); err == nil || !strings.Contains(err.Error(), "refused") {
		t.Fatalf("remove unlabelled = %v, want refusal", err)
	}
	if err := p.d.RemoveVolume(ctx, v, map[string]string{"modulo.database": "other"}); err == nil {
		t.Fatal("removed a volume with a different label value")
	}
	if err := p.d.RemoveVolume(ctx, v, nil); err == nil {
		t.Fatal("removed with no required label")
	}
	for _, n := range []string{plain, v} {
		if ok, _ := p.d.VolumeExists(ctx, n); !ok {
			t.Fatalf("%s was removed by a refused call", n)
		}
	}

	// VolumeSizes lists labelled volumes only, and is cheap.
	start := time.Now()
	sizes, err := p.d.VolumeSizes(ctx, "modulo.database")
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("VolumeSizes took %v", time.Since(start))
	if _, ok := sizes[v]; !ok {
		t.Fatalf("sizes %v lack %s", sizes, v)
	}
	if _, ok := sizes[plain]; ok {
		t.Fatalf("sizes include an unlabelled volume")
	}

	// A volume in use is not removed.
	c := p.spec("user", "sleep", "60")
	c.Mounts = []dockerx.Mount{{Source: v, Target: "/data"}}
	if _, err := p.d.CreateAndStart(ctx, c); err != nil {
		t.Fatal(err)
	}
	if err := p.d.RemoveVolume(ctx, v, map[string]string{"modulo.database": ""}); err == nil {
		t.Fatal("removed a volume that a container uses")
	}
	if err := p.d.RemoveKeepVolumes(ctx, c.Name); err != nil {
		t.Fatal(err)
	}
	if err := p.d.RemoveVolume(ctx, v, map[string]string{"modulo.database": "db1"}); err != nil {
		t.Fatalf("remove labelled: %v", err)
	}
	if ok, _ := p.d.VolumeExists(ctx, v); ok {
		t.Fatal("volume still exists")
	}
	if err := p.d.RemoveVolume(ctx, v, map[string]string{"modulo.database": ""}); err != nil {
		t.Fatalf("missing volume should be success: %v", err)
	}
}

func TestRemoveKeepVolumesKeepsData(t *testing.T) {
	p := newVolTest(t)
	ctx := context.Background()
	v := p.volume(t, "keep", map[string]string{"modulo.database": "k", "modulo.voltest": p.run})

	w := p.spec("w", "sleep", "60")
	w.ReadOnly = true
	w.User = "0:0" // the fresh volume is root-owned; this is a throwaway test container
	w.CapDrop = []string{"ALL"}
	w.Mounts = []dockerx.Mount{{Source: v, Target: "/data"}}
	if _, err := p.d.CreateAndStart(ctx, w); err != nil {
		t.Fatal(err)
	}
	if code, out, err := p.d.Exec(ctx, w.Name, []string{"sh", "-c", "echo precious > /data/f"}, nil, nil, 1024); err != nil || code != 0 {
		t.Fatalf("write: %d %q %v", code, out, err)
	}
	if err := p.d.RemoveKeepVolumes(ctx, w.Name); err != nil {
		t.Fatal(err)
	}
	if err := p.d.RemoveKeepVolumes(ctx, w.Name); err != nil {
		t.Fatalf("second remove (missing) should be success: %v", err)
	}
	if st, _ := p.d.InspectState(ctx, w.Name); st.Exists {
		t.Fatal("container still exists")
	}

	r := p.spec("r", "cat", "/data/f")
	r.User = "0:0"
	r.Mounts = []dockerx.Mount{{Source: v, Target: "/data", ReadOnly: true}}
	code, out, err := p.d.RunOneOff(ctx, r)
	if err != nil || code != 0 || strings.TrimSpace(out) != "precious" {
		t.Fatalf("read back: %d %q %v", code, out, err)
	}
}

func TestSpecMappingAndHealth(t *testing.T) {
	p := newVolTest(t)
	ctx := context.Background()
	v := p.volume(t, "sub", map[string]string{"modulo.voltest": p.run})

	// Seed v/grants/file through a throwaway container.
	seed := p.spec("seed", "sh", "-c", "mkdir -p /data/grants && echo g > /data/grants/file && echo secret > /data/other")
	seed.User = "0:0"
	seed.Mounts = []dockerx.Mount{{Source: v, Target: "/data"}}
	if code, out, err := p.d.RunOneOff(ctx, seed); err != nil || code != 0 {
		t.Fatalf("seed: %d %q %v", code, out, err)
	}

	stop := 3 * time.Second
	c := p.spec("map", "sleep", "300")
	c.ShmSize = 16 << 20
	c.StopTimeout = &stop
	c.Mounts = []dockerx.Mount{{Source: v, Target: "/g", ReadOnly: true, Subpath: "grants"}}
	c.Healthcheck = &dockerx.Healthcheck{Test: []string{"CMD", "test", "-d", "/g"}, Interval: time.Second, Timeout: time.Second, Retries: 2, StartPeriod: time.Second}
	c.Tmpfs = map[string]string{"/scratch": "size=4m,noexec,nosuid,nodev"}
	if _, err := p.d.CreateAndStart(ctx, c); err != nil {
		t.Fatal(err)
	}

	st, err := p.d.InspectState(ctx, c.Name)
	if err != nil || !st.Running {
		t.Fatalf("state %+v %v", st, err)
	}
	deadline := time.Now().Add(15 * time.Second)
	for st.Health != "healthy" && time.Now().Before(deadline) {
		time.Sleep(300 * time.Millisecond)
		st, _ = p.d.InspectState(ctx, c.Name)
	}
	if st.Health != "healthy" {
		t.Fatalf("health = %q, want healthy", st.Health)
	}

	// Only the subpath is visible.
	_, out, err := p.d.Exec(ctx, c.Name, []string{"sh", "-c", "ls /g; echo ---; cat /g/file; df -k /dev/shm | tail -1; grep ' /scratch ' /proc/mounts"}, nil, nil, 4096)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "file\n---\ng\n") || strings.Contains(out, "other") {
		t.Fatalf("subpath not applied: %q", out)
	}
	if !strings.Contains(out, "16384") {
		t.Errorf("shm size not applied: %q", out)
	}
	if !strings.Contains(out, "noexec") {
		t.Errorf("tmpfs options not applied: %q", out)
	}
	if b, err := exec.Command("docker", "inspect", "-f", "{{.Config.StopTimeout}}", c.Name).Output(); err != nil || strings.TrimSpace(string(b)) != "3" {
		t.Errorf("stop timeout = %q, %v", b, err)
	}

	// A container without a health check reports "".
	n := p.spec("nohc", "sleep", "60")
	if _, err := p.d.CreateAndStart(ctx, n); err != nil {
		t.Fatal(err)
	}
	if st, _ := p.d.InspectState(ctx, n.Name); st.Health != "" {
		t.Errorf("health without a check = %q", st.Health)
	}
	// An unhealthy check is reported.
	u := p.spec("sick", "sleep", "60")
	u.Healthcheck = &dockerx.Healthcheck{Test: []string{"CMD", "false"}, Interval: time.Second, Timeout: time.Second, Retries: 1}
	if _, err := p.d.CreateAndStart(ctx, u); err != nil {
		t.Fatal(err)
	}
	deadline = time.Now().Add(15 * time.Second)
	var h string
	for h != "unhealthy" && time.Now().Before(deadline) {
		time.Sleep(300 * time.Millisecond)
		s, _ := p.d.InspectState(ctx, u.Name)
		h = s.Health
	}
	if h != "unhealthy" {
		t.Fatalf("health = %q, want unhealthy", h)
	}
}

func TestExec(t *testing.T) {
	p := newVolTest(t)
	ctx := context.Background()
	c := p.spec("ex", "sleep", "300")
	if _, err := p.d.CreateAndStart(ctx, c); err != nil {
		t.Fatal(err)
	}
	// Warm the connection pool so the goroutine baseline is stable.
	if _, _, err := p.d.Exec(ctx, c.Name, []string{"true"}, nil, nil, 10); err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond)
	base := runtime.NumGoroutine()

	t.Run("stdin and exit code", func(t *testing.T) {
		code, out, err := p.d.Exec(ctx, c.Name, []string{"sh", "-c", "cat; exit 7"}, strings.NewReader("select 1;\n"), nil, 1024)
		if err != nil || code != 7 || out != "select 1;\n" {
			t.Fatalf("%d %q %v", code, out, err)
		}
	})
	t.Run("large stdin", func(t *testing.T) {
		in := bytes.Repeat([]byte("x"), 3<<20)
		code, out, err := p.d.Exec(ctx, c.Name, []string{"sh", "-c", "wc -c"}, bytes.NewReader(in), nil, 1024)
		if err != nil || code != 0 || strings.TrimSpace(out) != "3145728" {
			t.Fatalf("%d %q %v", code, out, err)
		}
	})
	t.Run("env and stderr", func(t *testing.T) {
		code, out, err := p.d.Exec(ctx, c.Name, []string{"sh", "-c", "echo $EXECVAR; echo oops >&2"}, nil, []string{"EXECVAR=hello"}, 1024)
		if err != nil || code != 0 || !strings.Contains(out, "hello") || !strings.Contains(out, "oops") {
			t.Fatalf("%d %q %v", code, out, err)
		}
	})
	t.Run("output cap", func(t *testing.T) {
		code, out, err := p.d.Exec(ctx, c.Name, []string{"sh", "-c", "head -c 5000000 /dev/zero"}, nil, nil, 1000)
		if err != nil || code != 0 || len(out) != 1000 {
			t.Fatalf("%d len=%d %v", code, len(out), err)
		}
	})
	t.Run("deadline", func(t *testing.T) {
		dctx, cancel := context.WithTimeout(ctx, 600*time.Millisecond)
		defer cancel()
		start := time.Now()
		_, _, err := p.d.Exec(dctx, c.Name, []string{"sleep", "30"}, strings.NewReader(""), nil, 100)
		if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) > 3*time.Second {
			t.Fatalf("err = %v after %v", err, time.Since(start))
		}
	})
	t.Run("cancel while stdin reader blocks", func(t *testing.T) {
		pr, pw := io.Pipe()
		cctx, cancel := context.WithCancel(ctx)
		go func() { time.Sleep(300 * time.Millisecond); cancel() }()
		start := time.Now()
		_, _, err := p.d.Exec(cctx, c.Name, []string{"cat"}, pr, nil, 100)
		if !errors.Is(err, context.Canceled) || time.Since(start) > 3*time.Second {
			t.Fatalf("err = %v after %v", err, time.Since(start))
		}
		pw.Close() // the caller's reader is the caller's to release
	})
	t.Run("errors carry no stdin or env", func(t *testing.T) {
		const secret = "hunter2-SECRET-stdin"
		const envSecret = "env-SECRET-value"
		_, _, err := p.d.Exec(ctx, c.Name, []string{"/no/such/binary"}, strings.NewReader(secret), []string{"K=" + envSecret}, 100)
		if err == nil {
			t.Log("exec of a missing binary returned an exit code, not an error")
		} else if strings.Contains(err.Error(), secret) || strings.Contains(err.Error(), envSecret) {
			t.Fatalf("error leaks input: %v", err)
		}
		_, _, err = p.d.Exec(ctx, p.name("missing"), []string{"true"}, strings.NewReader(secret), []string{"K=" + envSecret}, 100)
		if err == nil || strings.Contains(err.Error(), secret) || strings.Contains(err.Error(), envSecret) {
			t.Fatalf("missing container: %v", err)
		}
	})
	settle(t, base+1)
}

func TestRunOneShot(t *testing.T) {
	p := newVolTest(t)
	ctx := context.Background()
	if _, _, err := p.d.RunOneOff(ctx, p.spec("warm", "true")); err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond)
	base := runtime.NumGoroutine()

	t.Run("stdin echo and exit code", func(t *testing.T) {
		out, code, err := p.d.RunOneShot(ctx, p.spec("echo", "sh", "-c", "cat; echo err >&2; exit 3"), []byte(`{"q":1}`), 1024, 20*time.Second)
		if err != nil || code != 3 || string(out) != `{"q":1}` {
			t.Fatalf("%q %d %v", out, code, err)
		}
	})
	t.Run("big stdin", func(t *testing.T) {
		in := bytes.Repeat([]byte("y"), 2<<20)
		out, code, err := p.d.RunOneShot(ctx, p.spec("big", "cat"), in, 4<<20, 30*time.Second)
		if err != nil || code != 0 || len(out) != len(in) {
			t.Fatalf("len=%d %d %v", len(out), code, err)
		}
	})
	t.Run("no stdin", func(t *testing.T) {
		out, code, err := p.d.RunOneShot(ctx, p.spec("nostdin", "echo", "hi"), nil, 1024, 20*time.Second)
		if err != nil || code != 0 || string(out) != "hi\n" {
			t.Fatalf("%q %d %v", out, code, err)
		}
	})
	t.Run("output cap kills a runaway", func(t *testing.T) {
		start := time.Now()
		out, _, err := p.d.RunOneShot(ctx, p.spec("yes", "yes"), nil, 4096, 30*time.Second)
		if !errors.Is(err, dockerx.ErrOneShotOutputCap) || len(out) != 0 || time.Since(start) > 10*time.Second {
			t.Fatalf("len=%d err=%v after %v", len(out), err, time.Since(start))
		}
	})
	t.Run("deadline kills a sleeper", func(t *testing.T) {
		start := time.Now()
		_, _, err := p.d.RunOneShot(ctx, p.spec("sleep", "sleep", "60"), nil, 1024, 700*time.Millisecond)
		if !errors.Is(err, dockerx.ErrOneShotDeadline) || time.Since(start) > 10*time.Second {
			t.Fatalf("err=%v after %v", err, time.Since(start))
		}
	})
	t.Run("context cancel", func(t *testing.T) {
		cctx, cancel := context.WithCancel(ctx)
		go func() { time.Sleep(500 * time.Millisecond); cancel() }()
		start := time.Now()
		_, _, err := p.d.RunOneShot(cctx, p.spec("cancel", "sleep", "60"), nil, 1024, 30*time.Second)
		if !errors.Is(err, context.Canceled) || time.Since(start) > 10*time.Second {
			t.Fatalf("err=%v after %v", err, time.Since(start))
		}
	})
	t.Run("closed stdout but still running hits the deadline", func(t *testing.T) {
		_, _, err := p.d.RunOneShot(ctx, p.spec("closed", "sh", "-c", "exec >&-; sleep 60"), nil, 1024, 1500*time.Millisecond)
		if !errors.Is(err, dockerx.ErrOneShotDeadline) {
			t.Fatalf("err=%v", err)
		}
	})
	t.Run("errors carry no env or stdin", func(t *testing.T) {
		const envSecret = "env-SECRET-value"
		sp := p.spec("badimg", "true")
		sp.Image = "voltest-no-such-image:0"
		sp.Env = []string{"K=" + envSecret}
		_, _, err := p.d.RunOneShot(ctx, sp, []byte("stdin-SECRET"), 100, 10*time.Second)
		if err == nil || strings.Contains(err.Error(), envSecret) || strings.Contains(err.Error(), "stdin-SECRET") {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("zero deadline is refused", func(t *testing.T) {
		if _, _, err := p.d.RunOneShot(ctx, p.spec("zero", "true"), nil, 10, 0); err == nil {
			t.Fatal("want error")
		}
	})

	p.waitNoLeftovers(t)
	settle(t, base+1)
}

func TestEnsureVolumeRefusesAForeignVolume(t *testing.T) {
	p := newVolTest(t)
	ctx := context.Background()
	n := p.volume(t, "foreign", map[string]string{"modulo.database": "aaa"})
	if err := p.d.EnsureVolume(ctx, n, map[string]string{"modulo.database": "aaa"}); err != nil {
		t.Fatalf("the same labels must be accepted: %v", err)
	}
	if err := p.d.EnsureVolume(ctx, n, map[string]string{"modulo.database": "bbb"}); err == nil {
		t.Fatal("a volume labelled for another database was accepted")
	}
	plain := p.name("plain")
	if err := p.d.EnsureVolume(ctx, plain, nil); err != nil {
		t.Fatal(err)
	}
	p.vols = append(p.vols, plain)
	if err := p.d.EnsureVolume(ctx, plain, map[string]string{"modulo.database": "aaa"}); err == nil {
		t.Fatal("an unlabelled volume was accepted as ours")
	}
}

// The browser helper runs with the log driver "none" so row data it prints is
// never kept in a log file; the stdout attach must still deliver it.
func TestRunOneShotWithLogDriverNone(t *testing.T) {
	p := newVolTest(t)
	sp := p.spec("nolog", "sh", "-c", "cat")
	sp.LogConfig = dockerx.LogConfig{Type: "none"}
	out, code, err := p.d.RunOneShot(context.Background(), sp, []byte("row-data"), 1024, 20*time.Second)
	if err != nil || code != 0 || string(out) != "row-data" {
		t.Fatalf("%q %d %v", out, code, err)
	}
}

// ExecStream: stdout is streamed, stderr is dropped, the exit code
// is returned, and a failing writer or a cancelled context ends it.
func TestExecStream(t *testing.T) {
	p := newVolTest(t)
	ctx := context.Background()
	c := p.spec("exs", "sleep", "300")
	if _, err := p.d.CreateAndStart(ctx, c); err != nil {
		t.Fatal(err)
	}
	t.Run("large stdout, stderr dropped, env passed", func(t *testing.T) {
		var out bytes.Buffer
		code, err := p.d.ExecStream(ctx, c.Name, []string{"sh", "-c", "head -c 3000000 /dev/zero; echo $P9VAR; echo SECRET-ERR >&2; exit 3"}, []string{"P9VAR=hi"}, &out)
		if err != nil || code != 3 {
			t.Fatalf("%d %v", code, err)
		}
		if out.Len() != 3000000+3 || !strings.HasSuffix(out.String(), "hi\n") || strings.Contains(out.String(), "SECRET-ERR") {
			t.Fatalf("len %d", out.Len())
		}
	})
	t.Run("a failing writer is reported as such", func(t *testing.T) {
		code, err := p.d.ExecStream(ctx, c.Name, []string{"sh", "-c", "head -c 3000000 /dev/zero"}, nil, failWriter{})
		if !errors.Is(err, dockerx.ErrExecSink) || code != 0 {
			t.Fatalf("%d %v", code, err)
		}
	})
	t.Run("cancel ends it", func(t *testing.T) {
		cctx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
		defer cancel()
		start := time.Now()
		_, err := p.d.ExecStream(cctx, c.Name, []string{"sh", "-c", "sleep 20"}, nil, io.Discard)
		if err == nil || time.Since(start) > 5*time.Second {
			t.Fatalf("%v after %v", err, time.Since(start))
		}
	})
}

type failWriter struct{}

func (failWriter) Write([]byte) (int, error) { return 0, errors.New("disk full") }
