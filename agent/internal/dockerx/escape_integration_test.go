//go:build integration

package dockerx_test

import (
	"context"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ashis05/modulo/agent/internal/config"
	"github.com/ashis05/modulo/agent/internal/deploy"
	"github.com/ashis05/modulo/agent/internal/dockerx"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
)

// A fork bomb in an app container stops at the pids limit
// and the host stays fine. The container is created by the agent's own option
// builder (deploy.BuildSpec, then the dockerx client); only the limits are made
// smaller and the command is replaced.
//
// Safety, because this runs a real fork bomb on whatever machine runs the test:
//   - the container is created with a pids limit and a memory limit, and the test
//     reads both back from Docker and refuses to start the bomb unless they are set;
//   - the bomb only starts after that check (the container is created paused by
//     running `sleep` first and the bomb is started by exec afterwards).
//
// MODULO_FORKBOMB_PIDS (default 64) is the limit; in production the limit is
// deploy.PidsLimit (256).

func escapeDocker(t *testing.T) *dockerx.Client {
	t.Helper()
	if _, err := exec.LookPath("docker"); err != nil {
		t.Skip("docker CLI not installed: skipping the escape test")
	}
	d, err := dockerx.New()
	if err != nil {
		t.Skip("no docker client:", err)
	}
	t.Cleanup(func() { _ = d.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if err := d.Ping(ctx); err != nil {
		t.Skip("no docker daemon:", err)
	}
	if err := d.PullImage(ctx, busybox, dockerx.PullAuth{Password: config.NewSecret("")}); err != nil {
		t.Skip("cannot pull busybox:", err)
	}
	return d
}

// appDeployment is a made-up deployment of busybox on a throwaway project network.
func appDeployment(memoryMB int) (deploy.Deployment, string) {
	proj := uuid.New()
	dep := uuid.New()
	return deploy.Deployment{
		DeploymentID: dep, AppID: uuid.New(), ProjectID: proj,
		AppSlug: "escape", ProjectSlug: "escape", ImageRef: busybox,
		Port: 8080, CpuMillis: 250, MemoryMb: int32(memoryMB), ReadOnlyRootfs: true,
		HealthTimeoutSeconds: 60,
		SubnetIndex:          pgtype.Int4{Int32: 1, Valid: true},
	}, dockerx.NetworkName(proj.String())
}

func hostMemAvailableKB(t *testing.T) int64 {
	t.Helper()
	b, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		t.Skip("no /proc/meminfo on this host")
	}
	for _, l := range strings.Split(string(b), "\n") {
		if strings.HasPrefix(l, "MemAvailable:") {
			f := strings.Fields(l)
			n, _ := strconv.ParseInt(f[1], 10, 64)
			return n
		}
	}
	t.Skip("no MemAvailable in /proc/meminfo")
	return 0
}

func dockerOut(t *testing.T, timeout time.Duration, args ...string) (string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, "docker", args...).CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

func TestForkBombStopsAtPidsLimit(t *testing.T) {
	d := escapeDocker(t)
	limit := int64(64)
	if v := os.Getenv("MODULO_FORKBOMB_PIDS"); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n < 16 {
			t.Fatalf("MODULO_FORKBOMB_PIDS=%q", v)
		}
		limit = n
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	dep, net := appDeployment(64)
	if err := ensureFreeNetwork(ctx, d, dep.ProjectID.String(), 100, 40); err != nil {
		t.Fatalf("network: %v", err)
	}
	spec := deploy.BuildSpec(dep, nil, "")
	spec.PidsLimit = limit
	spec.RestartPolicy = ""
	spec.Cmd = []string{"sleep", "600"} // the bomb is started by exec, after the limits are checked
	if p := dockerx.HardeningProblems(spec, false); len(p) != 0 {
		t.Fatalf("spec is not hardened: %v", p)
	}
	t.Cleanup(func() {
		bg := context.Background()
		_ = d.Remove(bg, spec.Name)
		_ = d.RemoveNetwork(bg, net)
	})
	if _, err := d.CreateAndStart(ctx, spec); err != nil {
		t.Fatalf("start: %v", err)
	}

	// Refuse to run a fork bomb unless Docker confirms the limits.
	got, err := dockerOut(t, 20*time.Second, "inspect", "-f", "{{.HostConfig.PidsLimit}} {{.HostConfig.Memory}} {{.HostConfig.MemorySwap}}", spec.Name)
	if err != nil {
		t.Fatalf("inspect: %v: %s", err, got)
	}
	f := strings.Fields(got)
	if len(f) != 3 || f[0] != strconv.FormatInt(limit, 10) || f[1] != strconv.FormatInt(64<<20, 10) || f[2] != f[1] {
		t.Fatalf("limits are not what the builder should set (pids %d, memory 64 MiB, no swap): %q. Not running the fork bomb.", limit, got)
	}

	before := hostMemAvailableKB(t)
	// A real fork bomb: every copy starts two more, in the background, forever.
	bomb := "b(){ b|b& }; b"
	cmd := exec.Command("docker", "exec", "-d", spec.Name, "sh", "-c", bomb)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("exec bomb: %v: %s", err, out)
	}

	// The count climbs to the limit and stays there. Sample for a while.
	var maxSeen int64
	deadline := time.Now().Add(20 * time.Second)
	reached := false
	for time.Now().Before(deadline) {
		out, err := dockerOut(t, 15*time.Second, "stats", "--no-stream", "--format", "{{.PIDs}}", spec.Name)
		if err != nil {
			// docker itself must stay responsive: an error here is the failure.
			t.Fatalf("docker stats stopped answering during the bomb: %v: %s", err, out)
		}
		n, _ := strconv.ParseInt(strings.TrimSpace(out), 10, 64)
		if n > maxSeen {
			maxSeen = n
		}
		if n > limit {
			t.Fatalf("process count %d went above the limit %d", n, limit)
		}
		if n >= limit-2 {
			reached = true
		}
		time.Sleep(time.Second)
	}
	// Sampling can miss the peak, so the proof is the kernel's own counter below.

	// The container and the daemon still answer.
	st, err := d.InspectState(ctx, spec.Name)
	if err != nil || !st.Running {
		t.Fatalf("container state after the bomb: %+v err %v", st, err)
	}
	// The host kept its memory: the container is capped at 64 MiB, so MemAvailable must
	// not fall by more than that plus a wide margin for the rest of the machine (other programs move it too).
	after := hostMemAvailableKB(t)
	if drop := before - after; drop > 1024*1024 {
		t.Errorf("host MemAvailable fell by %d MiB during the bomb", drop/1024)
	}
	// The kernel reports the limit being hit: pids.events "max N" counts forks refused
	// at the limit. That is the proof; sampling can miss the peak. If the counter
	// cannot be read, fall back to the sampled near-limit check.
	ev, evErr := dockerOut(t, 20*time.Second, "exec", spec.Name, "cat", "/sys/fs/cgroup/pids.events")
	maxEvents := int64(-1) // -1: not readable
	if evErr == nil {
		t.Logf("pids.events: %s", strings.ReplaceAll(ev, "\n", " "))
		for _, l := range strings.Split(ev, "\n") {
			if f := strings.Fields(l); len(f) == 2 && f[0] == "max" {
				if n, err := strconv.ParseInt(f[1], 10, 64); err == nil {
					maxEvents = n
				}
			}
		}
	}
	switch {
	case maxEvents > 0:
		// proved: fork was refused at the limit
	case maxEvents == 0:
		t.Errorf("pids.events max is 0: fork was never refused at the limit, the test proves nothing")
	case !reached:
		t.Errorf("pids.events unreadable and the bomb never got near the limit (max seen %d of %d): the test proves nothing", maxSeen, limit)
	}

	// docker stop works (init forwards SIGTERM, then SIGKILL kills the whole group).
	start := time.Now()
	if err := d.Stop(ctx, spec.Name, 5*time.Second); err != nil {
		t.Fatalf("stop: %v", err)
	}
	st, _ = d.InspectState(ctx, spec.Name)
	if st.Running {
		t.Fatal("container still running after stop")
	}
	t.Logf("fork bomb: limit %d, max processes seen %d, stop took %v, host MemAvailable %d -> %d MiB",
		limit, maxSeen, time.Since(start).Round(time.Millisecond), before/1024, after/1024)
}
