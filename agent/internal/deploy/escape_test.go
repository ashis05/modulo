package deploy

import (
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/ashis05/modulo/agent/internal/dockerx"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/network"
)

// Whatever an app, its image or its env asks for, the Docker
// request the agent sends stays hardened. These tests build the request with the
// real code (BuildSpec, then dockerx.CreateRequest) and assert on what Docker
// would receive, not on the intermediate spec.

var update = flag.Bool("update", false, "rewrite the golden files in testdata/")

// requestFor is the final Docker request for an app deployment.
func requestFor(t *testing.T, d Deployment, env map[string]string, imageUser string) (*container.Config, *container.HostConfig, *network.NetworkingConfig) {
	t.Helper()
	spec := BuildSpec(d, env, imageUser)
	if p := dockerx.HardeningProblems(spec, !d.ReadOnlyRootfs); len(p) != 0 {
		t.Fatalf("spec is not hardened: %v", p)
	}
	return dockerx.CreateRequest(spec, spec.AutoRemove, false)
}

// assertHardRequest checks the hardening list field by field.
func assertHardRequest(t *testing.T, what string, cfg *container.Config, hc *container.HostConfig, nc *network.NetworkingConfig, wantNet string, wantReadOnly bool) {
	t.Helper()
	bad := func(format string, a ...any) { t.Errorf(what+": "+format, a...) }

	if hc.Privileged {
		bad("Privileged is true")
	}
	if !reflect.DeepEqual(hc.CapDrop, []string{"ALL"}) {
		bad("CapDrop = %v, want [ALL]", hc.CapDrop)
	}
	if len(hc.CapAdd) != 0 {
		bad("CapAdd = %v, want none", hc.CapAdd)
	}
	if !reflect.DeepEqual(hc.SecurityOpt, []string{"no-new-privileges:true"}) {
		bad("SecurityOpt = %v, want only no-new-privileges:true (no seccomp/apparmor override)", hc.SecurityOpt)
	}
	if len(hc.Binds) != 0 || len(hc.Mounts) != 0 || len(hc.VolumesFrom) != 0 {
		bad("binds %v, mounts %v, volumes-from %v: want none", hc.Binds, hc.Mounts, hc.VolumesFrom)
	}
	if len(hc.PortBindings) != 0 || hc.PublishAllPorts || len(cfg.ExposedPorts) != 0 {
		bad("ports are published or exposed: %v / %v / %v", hc.PortBindings, hc.PublishAllPorts, cfg.ExposedPorts)
	}
	if hc.PidMode != "" || hc.IpcMode != "" || hc.UTSMode != "" || hc.UsernsMode != "" || hc.CgroupnsMode != "" || hc.Cgroup != "" {
		bad("host namespace fields set: pid=%q ipc=%q uts=%q userns=%q cgroupns=%q cgroup=%q", hc.PidMode, hc.IpcMode, hc.UTSMode, hc.UsernsMode, hc.CgroupnsMode, hc.Cgroup)
	}
	if len(hc.Devices) != 0 || len(hc.DeviceCgroupRules) != 0 || len(hc.DeviceRequests) != 0 {
		bad("devices requested")
	}
	if len(hc.Sysctls) != 0 || len(hc.ExtraHosts) != 0 || len(hc.Links) != 0 || len(hc.DNS) != 0 || len(hc.GroupAdd) != 0 || len(hc.MaskedPaths) != 0 || len(hc.ReadonlyPaths) != 0 {
		bad("sysctls/extra hosts/links/dns/group-add/path overrides set")
	}
	if hc.ReadonlyRootfs != wantReadOnly {
		bad("ReadonlyRootfs = %v, want %v", hc.ReadonlyRootfs, wantReadOnly)
	}
	if hc.Init == nil || !*hc.Init {
		bad("init is off")
	}
	if cfg.User == "" || dockerx.IsRootUser(cfg.User) {
		bad("user %q is root or empty", cfg.User)
	}
	if hc.PidsLimit == nil || *hc.PidsLimit <= 0 || *hc.PidsLimit > PidsLimit {
		bad("PidsLimit = %v, want 1..%d", hc.PidsLimit, PidsLimit)
	}
	if hc.Memory <= 0 || hc.MemorySwap != hc.Memory {
		bad("Memory %d, MemorySwap %d: want a limit and no swap", hc.Memory, hc.MemorySwap)
	}
	if hc.NanoCPUs <= 0 {
		bad("no CPU limit")
	}
	if string(hc.NetworkMode) != wantNet {
		bad("NetworkMode = %q, want %q", hc.NetworkMode, wantNet)
	}
	if !strings.HasPrefix(wantNet, dockerx.NetworkPrefix) {
		bad("test bug: %q is not a project network", wantNet)
	}
	if nc == nil || len(nc.EndpointsConfig) != 1 || nc.EndpointsConfig[wantNet] == nil {
		bad("want exactly one network %q, got %+v", wantNet, nc)
	}
	if hc.RestartPolicy.Name != "unless-stopped" {
		bad("restart policy %q", hc.RestartPolicy.Name)
	}
	if cfg.Entrypoint != nil || cfg.Cmd != nil || cfg.WorkingDir != "" || cfg.Hostname != "" {
		bad("entrypoint/cmd/workdir/hostname overridden: %v %v %q %q", cfg.Entrypoint, cfg.Cmd, cfg.WorkingDir, cfg.Hostname)
	}
}

// The HostConfig fields that may be non-zero on an app. A new field in the
// request fails here first, then in the golden file.
func allowedHostConfigKeys(readOnly bool) []string {
	k := []string{"CapDrop", "Init", "LogConfig", "Memory", "MemorySwap", "NanoCpus", "NetworkMode",
		"PidsLimit", "RestartPolicy", "SecurityOpt", "Ulimits"}
	if readOnly {
		k = append(k, "ReadonlyRootfs", "Tmpfs")
	}
	sort.Strings(k)
	return k
}

// nonZeroKeys lists the top-level JSON keys of v that carry a value. The JSON
// form of HostConfig has no omitempty on most fields, so a zero value is an
// empty string, 0, false, null or an empty list/map. ConsoleSize is [0,0] and
// carries no value, so it is skipped.
func nonZeroKeys(t *testing.T, v any) []string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	var out []string
	for k, val := range m {
		if k == "ConsoleSize" {
			continue
		}
		switch x := val.(type) {
		case nil:
		case bool:
			if x {
				out = append(out, k)
			}
		case float64:
			if x != 0 {
				out = append(out, k)
			}
		case string:
			if x != "" {
				out = append(out, k)
			}
		case []any:
			if len(x) != 0 {
				out = append(out, k)
			}
		case map[string]any:
			if len(x) != 0 {
				out = append(out, k)
			}
		default:
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out
}

func TestRequestIsHardForHostileInputs(t *testing.T) {
	// What an attacker controls: the image's own user, env variable names and values
	// (including ones that look like Docker options) and the app's own settings.
	hostileEnv := map[string]string{
		"privileged": "true", "PRIVILEGED": "true", "cap_add": "ALL", "CAP_ADD": "SYS_ADMIN",
		"devices": "/dev/mem", "volumes": "/:/host", "network_mode": "host", "pid": "host",
		"security_opt": "seccomp=unconfined", "user": "root", "ports": "22:22", "PORT": "22", "HOSTNAME": "evil",
		"LD_PRELOAD": "/x.so", "DOCKER_HOST": "unix:///var/run/docker.sock",
	}
	users := []string{"", "root", "0", "0:0", "00", "root:root", "0:1000", "00:0", "+0", "-0", "+0:+0", "1001:1001", "65532:65532"}
	for _, ro := range []bool{true, false} {
		for _, u := range users {
			d := testDeployment()
			d.ReadOnlyRootfs = ro
			cfg, hc, nc := requestFor(t, d, hostileEnv, u)
			what := "user=" + u
			if want := AppUser(u); cfg.User != want {
				t.Errorf("%s: cfg.User = %q, want %q", what, cfg.User, want)
			}
			assertHardRequest(t, what, cfg, hc, nc, "proj_"+d.ProjectID.String(), ro)
			// The platform's PORT and HOSTNAME come last and win; a user value for them is dropped.
			n := len(cfg.Env)
			if cfg.Env[n-2] != "PORT=8080" || cfg.Env[n-1] != "HOSTNAME=0.0.0.0" {
				t.Errorf("%s: env tail %v", what, cfg.Env[n-2:])
			}
			for _, e := range cfg.Env[:n-2] {
				if strings.HasPrefix(e, "PORT=") || strings.HasPrefix(e, "HOSTNAME=") {
					t.Errorf("%s: user %s survived", what, e)
				}
			}
			got := nonZeroKeys(t, hc)
			want := allowedHostConfigKeys(ro)
			if !reflect.DeepEqual(got, want) {
				t.Errorf("%s: HostConfig has non-zero fields %v, allowed %v", what, got, want)
			}
		}
	}
}

func TestProbeRequestIsHard(t *testing.T) {
	d := testDeployment()
	spec, err := ProbeSpec(d, "modulo-hello-55559abc")
	if err != nil {
		t.Fatal(err)
	}
	cfg, hc, nc := dockerx.CreateRequest(spec, spec.AutoRemove, false)
	// A probe has no restart policy and its own command; the rest is the app list.
	if hc.RestartPolicy.Name != "" || len(cfg.Cmd) == 0 {
		t.Fatalf("probe restart %q cmd %v", hc.RestartPolicy.Name, cfg.Cmd)
	}
	hc.RestartPolicy.Name = "unless-stopped"
	cfg.Cmd = nil
	assertHardRequest(t, "probe", cfg, hc, nc, "proj_"+d.ProjectID.String(), true)
}

func TestGoldenAppRequest(t *testing.T) {
	cases := map[string]bool{"app_readonly": true, "app_writable": false}
	for name, ro := range cases {
		d := testDeployment()
		d.ReadOnlyRootfs = ro
		cfg, hc, nc := requestFor(t, d, map[string]string{"A": "1", "SECRET_KEY": "not-printed"}, "1001:1001")
		// Values of the user's variables are secrets: the golden file keeps names only.
		cfgCopy := *cfg
		cfgCopy.Env = envNames(cfg.Env)
		got, err := json.MarshalIndent(map[string]any{"Config": cfgCopy, "HostConfig": hc, "NetworkingConfig": nc}, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, '\n')
		path := filepath.Join("testdata", name+"_create_request.golden.json")
		if *update {
			if err := os.MkdirAll("testdata", 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, got, 0o644); err != nil {
				t.Fatal(err)
			}
			continue
		}
		want, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("%v (create it with: go test ./agent/internal/deploy -run TestGoldenAppRequest -update)", err)
		}
		if string(want) != string(got) {
			t.Errorf("%s changed. A new or changed Docker option needs a security review; if intended, run go test ./agent/internal/deploy -run TestGoldenAppRequest -update and review the diff.\n--- got ---\n%s", name, got)
		}
	}
}

func envNames(env []string) []string {
	out := make([]string, len(env))
	for i, e := range env {
		k, _, _ := strings.Cut(e, "=")
		out[i] = k + "=<value>"
	}
	return out
}
