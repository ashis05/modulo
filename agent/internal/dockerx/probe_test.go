//go:build probe

package dockerx_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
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

// The isolation probe runner.
//
//	go test -tags=probe -count=1 -v -run TestIsolationProbe ./agent/internal/dockerx
//
// It builds an app container with the agent's real option builder (deploy.BuildSpec,
// then the dockerx client's own create path), on a throwaway project network, next to
// a second project network that holds a listener, and runs scripts/isolation-probe/probe.sh
// inside it. Only the command is replaced; every hardening field is the builder's.
// Everything it creates is removed again.
//
// Environment (all optional). Every PROBE_* variable is passed into the probe, see
// probe.sh for the list; the most useful on a production host are PROBE_FIREWALL=1,
// PROBE_HOST_IPS and PROBE_EXTRA_TCP.
//   MODULO_PROBE_IMAGE      image to run the probe in (default busybox:1.37.0, the pinned probe image)
//   MODULO_PROBE_MEMORY_MB  the app's memory limit (default 128)
//   MODULO_PROBE_WRITABLE   1 to run the app with a writable root (the per-app toggle)

const probeScriptPath = "../../../scripts/isolation-probe/probe.sh"

type probeEnv struct {
	d        *dockerx.Client
	netA     string
	netB     string
	listener string
	peerIP   string
}

func probeSetup(t *testing.T) *probeEnv {
	t.Helper()
	if _, err := exec.LookPath("docker"); err != nil {
		t.Skip("docker CLI not installed: skipping the isolation probe")
	}
	d, err := dockerx.New()
	if err != nil {
		t.Skip("no docker client:", err)
	}
	t.Cleanup(func() { _ = d.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	if err := d.Ping(ctx); err != nil {
		t.Skip("no docker daemon:", err)
	}
	image := probeImage()
	if err := d.PullImage(ctx, image, dockerx.PullAuth{Password: config.NewSecret("")}); err != nil {
		t.Skip("cannot pull "+image+":", err)
	}

	depA, netA := probeDeployment(t)
	depB, netB := probeDeployment(t)
	if err := ensureFreeNetwork(ctx, d, depA.ProjectID.String(), 150, 40); err != nil {
		t.Fatalf("network A: %v", err)
	}
	if err := ensureFreeNetwork(ctx, d, depB.ProjectID.String(), 150, 40); err != nil {
		t.Fatalf("network B: %v", err)
	}
	pe := &probeEnv{d: d, netA: netA, netB: netB}

	// A listener on the other project's network, built by the same option builder.
	spec := deploy.BuildSpec(depB, nil, "")
	spec.Image = image
	spec.Name = "modulo-probe-peer-" + depB.DeploymentID.String()[:8]
	spec.RestartPolicy = ""
	spec.Cmd = []string{"sh", "-c", "while true; do echo hi | nc -l -p 8080; done"}
	pe.listener = spec.Name
	t.Cleanup(func() {
		bg := context.Background()
		_ = d.Remove(bg, spec.Name)
		_ = d.RemoveNetwork(bg, netA)
		_ = d.RemoveNetwork(bg, netB)
	})
	if _, err := d.CreateAndStart(ctx, spec); err != nil {
		t.Fatalf("start listener: %v", err)
	}
	out, err := exec.Command("docker", "inspect", "-f", `{{(index .NetworkSettings.Networks "`+netB+`").IPAddress}}`, spec.Name).CombinedOutput()
	if err != nil {
		t.Fatalf("inspect listener: %v: %s", err, out)
	}
	pe.peerIP = strings.TrimSpace(string(out))

	// Positive control for check 10: a container on the listener's own network reaches it.
	ctl := deploy.BuildSpec(depB, nil, "")
	ctl.Image, ctl.Name, ctl.RestartPolicy = image, "modulo-probe-ctl-"+depB.DeploymentID.String()[:8], ""
	ctl.Cmd = []string{"sh", "-c", "for i in 1 2 3 4 5 6 7 8 9 10; do nc -z -w 2 " + pe.peerIP + " 8080 && exit 0; sleep 1; done; exit 1"}
	code, logs, err := d.RunProbe(ctx, ctl)
	if err != nil || code != 0 {
		t.Fatalf("the listener %s:8080 is not reachable from its own network (control failed): code %d err %v %s", pe.peerIP, code, err, logs)
	}
	return pe
}

func probeImage() string {
	if v := os.Getenv("MODULO_PROBE_IMAGE"); v != "" {
		return v
	}
	return "busybox:1.37.0"
}

// probeDeployment is a made-up app deployment; the project id gives the network name.
func probeDeployment(t *testing.T) (deploy.Deployment, string) {
	t.Helper()
	mem := 128
	if v := os.Getenv("MODULO_PROBE_MEMORY_MB"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 32 {
			t.Fatalf("MODULO_PROBE_MEMORY_MB=%q", v)
		}
		mem = n
	}
	proj := uuid.New()
	return deploy.Deployment{
		DeploymentID: uuid.New(), AppID: uuid.New(), ProjectID: proj,
		AppSlug: "probe", ProjectSlug: "probe", ImageRef: probeImage(),
		Port: 8080, CpuMillis: 500, MemoryMb: int32(mem), ReadOnlyRootfs: os.Getenv("MODULO_PROBE_WRITABLE") != "1",
		HealthTimeoutSeconds: 60,
		SubnetIndex:          pgtype.Int4{Int32: 1, Valid: true},
	}, dockerx.NetworkName(proj.String())
}

// probeCmd is `sh -c <script> probe`, like the health check does it: the script
// is one constant argument and nothing is spliced into it.
func probeCmd(t *testing.T) []string {
	t.Helper()
	b, err := os.ReadFile(filepath.FromSlash(probeScriptPath))
	if err != nil {
		t.Fatal(err)
	}
	return []string{"sh", "-c", string(b), "probe"}
}

// passEnv copies every PROBE_* variable of the test process into the container.
func passEnv() []string {
	var out []string
	for _, e := range os.Environ() {
		if strings.HasPrefix(e, "PROBE_") {
			out = append(out, e)
		}
	}
	return out
}

func parseProbe(out string) (pass, fail, skip []string) {
	for _, l := range strings.Split(out, "\n") {
		l = strings.TrimSpace(l)
		switch {
		case strings.HasPrefix(l, "PASS "):
			pass = append(pass, strings.Fields(l)[1])
		case strings.HasPrefix(l, "FAIL "):
			fail = append(fail, strings.Fields(l)[1])
		case strings.HasPrefix(l, "SKIP "):
			skip = append(skip, strings.Fields(l)[1])
		}
	}
	return
}

// TestIsolationProbe runs the probe in a container built exactly like an app's.
func TestIsolationProbe(t *testing.T) {
	pe := probeSetup(t)
	// Slow name lookups on some hosts push the run past five minutes.
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()

	dep, _ := probeDeployment(t)
	dep.ProjectID = uuid.MustParse(strings.TrimPrefix(pe.netA, dockerx.NetworkPrefix))
	spec := deploy.BuildSpec(dep, nil, "")
	if p := dockerx.HardeningProblems(spec, !dep.ReadOnlyRootfs); len(p) != 0 {
		t.Fatalf("the builder's own spec is not hardened: %v", p)
	}
	spec.Name = "modulo-probe-run-" + dep.DeploymentID.String()[:8]
	spec.RestartPolicy = ""
	spec.Cmd = probeCmd(t)
	spec.Env = append(spec.Env, "PROBE_PEER_IP="+pe.peerIP, "PROBE_ROOTFS="+map[bool]string{true: "ro", false: "rw"}[dep.ReadOnlyRootfs])
	spec.Env = append(spec.Env, passEnv()...)

	code, out, err := pe.d.RunProbe(ctx, spec)
	if err != nil {
		t.Fatalf("run probe: %v", err)
	}
	t.Logf("probe output (exit %d):\n%s", code, out)
	_, fails, _ := parseProbe(out)
	if len(fails) > 0 || code != 0 {
		t.Fatalf("isolation probe failed (exit %d): %v", code, fails)
	}
	if !strings.Contains(out, "PASS 12_internet_works") {
		t.Errorf("the positive control did not pass: the other PASS lines mean nothing")
	}
	if !strings.Contains(out, "SUMMARY ") {
		t.Errorf("no SUMMARY line: the script did not run to the end")
	}
}

// TestIsolationProbeDetectsWeakContainer proves the probe can fail: the same script
// in a container that is deliberately NOT hardened (root, default capabilities, no
// pids limit, writable root) must report FAIL for the checks that are about those
// settings. Nothing here changes the agent; the weak container is built by hand.
func TestIsolationProbeDetectsWeakContainer(t *testing.T) {
	pe := probeSetup(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	dep, _ := probeDeployment(t)
	dep.ProjectID = uuid.MustParse(strings.TrimPrefix(pe.netA, dockerx.NetworkPrefix))
	spec := deploy.BuildSpec(dep, nil, "")
	spec.Name = "modulo-probe-weak-" + dep.DeploymentID.String()[:8]
	spec.RestartPolicy = ""
	spec.User = "0:0"
	spec.CapDrop = nil
	spec.NoNewPrivileges = false
	spec.ReadOnly = false
	spec.Tmpfs = nil
	spec.PidsLimit = 0 // unlimited
	spec.Cmd = probeCmd(t)
	spec.Env = append(spec.Env, "PROBE_PEER_IP="+pe.peerIP, "PROBE_ROOTFS=ro", "PROBE_OOM=0")

	code, out, err := pe.d.RunProbe(ctx, spec)
	if err != nil {
		t.Fatalf("run weak probe: %v", err)
	}
	t.Logf("weak container output (exit %d):\n%s", code, out)
	_, fails, _ := parseProbe(out)
	if code == 0 {
		t.Fatal("the probe exited 0 for a root, unconfined container")
	}
	have := map[string]bool{}
	for _, f := range fails {
		have[f] = true
	}
	for _, want := range []string{"03_non_root_uid", "04_caps_nnp_seccomp", "05_no_mount_chown_rawsock", "13_pids_limit_stops_forkbomb", "15_rootfs_policy"} {
		if !have[want] {
			t.Errorf("the probe did not FAIL %s for a weak container", want)
		}
	}
}
