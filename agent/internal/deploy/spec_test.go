package deploy

import (
	"github.com/ashis05/modulo/contracts"
	"reflect"
	"strings"
	"testing"

	"github.com/ashis05/modulo/agent/internal/dockerx"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
)

func testDeployment() Deployment {
	return Deployment{
		DeploymentID:         uuid.MustParse("0198a3c4-1111-7222-8333-444455559abc"),
		AppID:                uuid.MustParse("0198a3c4-2222-7222-8333-444455550001"),
		ProjectID:            uuid.MustParse("0198a3c4-3333-7222-8333-444455550002"),
		AppSlug:              "hello",
		ProjectSlug:          "demo",
		ImageRef:             "127.0.0.1:5000/demo/hello:abcdef1",
		Port:                 8080,
		CpuMillis:            500,
		MemoryMb:             256,
		ReadOnlyRootfs:       true,
		HealthTimeoutSeconds: 60,
		SubnetIndex:          pgtype.Int4{Int32: 3, Valid: true},
	}
}

func TestBuildSpecEveryField(t *testing.T) {
	d := testDeployment()
	got := BuildSpec(d, map[string]string{"B": "2", "A": "1", "PORT": "1", "HOSTNAME": "evil"}, "1001:1001")
	want := dockerx.ContainerSpec{
		Name:            "modulo-hello-55559abc",
		Image:           "127.0.0.1:5000/demo/hello:abcdef1",
		User:            "1001:1001",
		CapDrop:         []string{"ALL"},
		NoNewPrivileges: true,
		ReadOnly:        true,
		Tmpfs:           map[string]string{"/tmp": "size=64m,noexec,nosuid,nodev,mode=1777"},
		PidsLimit:       256,
		Memory:          256 << 20,
		NanoCPUs:        500_000_000,
		Network:         "proj_0198a3c4-3333-7222-8333-444455550002",
		Aliases:         []string{"modulo-hello-55559abc"},
		Labels: map[string]string{
			"modulo.project":    "0198a3c4-3333-7222-8333-444455550002",
			"modulo.app":        "hello",
			"modulo.deployment": "0198a3c4-1111-7222-8333-444455559abc",
		},
		Env:           []string{"A=1", "B=2", "PORT=8080", "HOSTNAME=0.0.0.0"},
		LogConfig:     dockerx.LogConfig{Type: "json-file", Config: map[string]string{"max-size": "10m", "max-file": "3"}},
		RestartPolicy: "unless-stopped",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("spec mismatch\n got: %+v\nwant: %+v", got, want)
	}
	if p := dockerx.HardeningProblems(got, false); len(p) != 0 {
		t.Fatalf("hardening problems: %v", p)
	}
	if len(got.Mounts) != 0 || got.AutoRemove {
		t.Fatal("an app container has no mounts and is not auto-removed")
	}
}

func TestBuildSpecWritableOptOut(t *testing.T) {
	d := testDeployment()
	d.ReadOnlyRootfs = false
	got := BuildSpec(d, nil, "1001:1001")
	if got.ReadOnly || got.Tmpfs != nil {
		t.Fatalf("writable app: ReadOnly=%v Tmpfs=%v", got.ReadOnly, got.Tmpfs)
	}
	if p := dockerx.HardeningProblems(got, true); len(p) != 0 {
		t.Fatalf("still hardened apart from the root fs: %v", p)
	}
	if p := dockerx.HardeningProblems(got, false); len(p) != 1 {
		t.Fatalf("the writable root must be reported when not allowed: %v", p)
	}
}

func TestAppUserForcesNonRoot(t *testing.T) {
	for _, u := range []string{"", "root", "0", "0:0", "00", "root:root"} {
		if got := AppUser(u); got != "1000:1000" {
			t.Errorf("AppUser(%q) = %q, want 1000:1000", u, got)
		}
	}
	for _, u := range []string{"1001:1001", "65532:65532"} {
		if got := AppUser(u); got != u {
			t.Errorf("AppUser(%q) = %q, want it kept", u, got)
		}
	}
}

// Changing any single hardening field must make the check fail.
func TestEveryHardeningFieldMatters(t *testing.T) {
	good := BuildSpec(testDeployment(), nil, "")
	probe, err := ProbeSpec(testDeployment(), good.Name)
	if err != nil {
		t.Fatal(err)
	}
	for name, base := range map[string]dockerx.ContainerSpec{"app": good, "probe": probe} {
		if p := dockerx.HardeningProblems(base, false); len(p) != 0 {
			t.Fatalf("%s starts hardened, got %v", name, p)
		}
		breakers := map[string]func(*dockerx.ContainerSpec){
			"root user":       func(s *dockerx.ContainerSpec) { s.User = "0:0" },
			"empty user":      func(s *dockerx.ContainerSpec) { s.User = "" },
			"cap add":         func(s *dockerx.ContainerSpec) { s.CapDrop = []string{"NET_RAW"} },
			"no cap drop":     func(s *dockerx.ContainerSpec) { s.CapDrop = nil },
			"new privileges":  func(s *dockerx.ContainerSpec) { s.NoNewPrivileges = false },
			"writable root":   func(s *dockerx.ContainerSpec) { s.ReadOnly = false },
			"no pids limit":   func(s *dockerx.ContainerSpec) { s.PidsLimit = 0 },
			"no memory limit": func(s *dockerx.ContainerSpec) { s.Memory = 0 },
			"no cpu limit":    func(s *dockerx.ContainerSpec) { s.NanoCPUs = 0 },
			"wrong network":   func(s *dockerx.ContainerSpec) { s.Network = "modulo_internal" },
			"no network":      func(s *dockerx.ContainerSpec) { s.Network = "" },
			"a mount": func(s *dockerx.ContainerSpec) {
				s.Mounts = []dockerx.Mount{{Source: "/var/run/docker.sock", Target: "/s"}}
			},
			"unbounded logs":   func(s *dockerx.ContainerSpec) { s.LogConfig = dockerx.LogConfig{} },
			"monitoring net":   func(s *dockerx.ContainerSpec) { s.Network = "monitoring" },
			"internal network": func(s *dockerx.ContainerSpec) { s.Network = "modulo_internal" },
		}
		for what, mutate := range breakers {
			s := base
			s.CapDrop = append([]string(nil), base.CapDrop...)
			mutate(&s)
			if len(dockerx.HardeningProblems(s, false)) == 0 {
				t.Errorf("%s: %q was not caught", name, what)
			}
		}
	}
}

func TestProbeSpec(t *testing.T) {
	d := testDeployment()
	d.HealthPath = pgtype.Text{String: "/healthz", Valid: true}
	got, err := ProbeSpec(d, "modulo-hello-55559abc")
	if err != nil {
		t.Fatal(err)
	}
	if got.Name != "modulo-probe-55559abc" || got.User != "65534:65534" || !got.ReadOnly || !got.AutoRemove {
		t.Fatalf("probe = %+v", got)
	}
	if got.Memory != 16<<20 || got.PidsLimit != 16 || got.NanoCPUs != 100_000_000 {
		t.Fatalf("probe limits = %d %d %d", got.Memory, got.PidsLimit, got.NanoCPUs)
	}
	if got.Labels["modulo.probe"] != "1" || got.Labels["modulo.app"] != "" {
		t.Fatalf("probe labels = %v", got.Labels)
	}
	if !strings.Contains(got.Image, "@sha256:") {
		t.Fatalf("probe image %q is not pinned by digest", got.Image)
	}
	// Values travel as separate argv entries after a constant script.
	want := []string{"sh", "-c", probeScript, "probe", "modulo-hello-55559abc", "8080", "/healthz", "60"}
	if !reflect.DeepEqual(got.Cmd, want) {
		t.Fatalf("argv = %q", got.Cmd)
	}
	if strings.Contains(probeScript, "modulo-hello") || strings.Contains(probeScript, "/healthz") {
		t.Fatal("the script must not contain per-deploy values")
	}
	if p := dockerx.HardeningProblems(got, false); len(p) != 0 {
		t.Fatalf("hardening problems: %v", p)
	}
	d.HealthPath = pgtype.Text{}
	tcp, _ := ProbeSpec(d, "x")
	if tcp.Cmd[6] != "" {
		t.Fatalf("a TCP check has an empty path argument, got %q", tcp.Cmd[6])
	}
}

func TestProbeSpecRefusesHostileInput(t *testing.T) {
	d := testDeployment()
	for _, p := range []string{"/a b", "/a;rm -rf", "/a\nb", "/$(x)`", "/" + strings.Repeat("a", 200), "nopath"} {
		d.HealthPath = pgtype.Text{String: p, Valid: true}
		if _, err := ProbeSpec(d, "x"); err == nil {
			t.Errorf("path %q accepted", p)
		}
	}
	d.HealthPath = pgtype.Text{String: "/ok?a=1&b=2", Valid: true}
	if _, err := ProbeSpec(d, "x"); err != nil {
		t.Errorf("ordinary path refused: %v", err)
	}
	d.HealthTimeoutSeconds = 5
	if _, err := ProbeSpec(d, "x"); err == nil {
		t.Error("timeout 5 accepted")
	}
}

func TestShortIDDiffersAcrossNearbyDeployments(t *testing.T) {
	a := uuid.MustParse("0198a3c4-1111-7222-8333-4444555500aa")
	b := uuid.MustParse("0198a3c4-1112-7222-8333-4444555500bb")
	if ShortID(a) == ShortID(b) {
		t.Fatal("short ids collide")
	}
}

// The release container is the app's twin: every field equals the app spec
// except the ones that make it a one-shot.
func TestBuildReleaseSpecIsTheAppsTwin(t *testing.T) {
	d := testDeployment()
	env := map[string]string{"B": "2", "A": "1"}
	app := BuildSpec(d, env, "1001:1001")
	rel := BuildReleaseSpec(d, env, "1001:1001", "npx prisma migrate deploy")

	if rel.Name != "modulo-release-hello-55559abc" {
		t.Fatalf("name = %q", rel.Name)
	}
	if !reflect.DeepEqual(rel.Entrypoint, []string{"/bin/sh", "-c"}) || !reflect.DeepEqual(rel.Cmd, []string{"npx prisma migrate deploy"}) {
		t.Fatalf("entrypoint %v cmd %v", rel.Entrypoint, rel.Cmd)
	}
	if rel.Aliases != nil || rel.RestartPolicy != "" || rel.LogConfig.Type != "none" || len(rel.Mounts) != 0 {
		t.Fatalf("aliases %v restart %q log %q mounts %v", rel.Aliases, rel.RestartPolicy, rel.LogConfig.Type, rel.Mounts)
	}
	if rel.Labels[contracts.LabelRelease] != "1" {
		t.Fatalf("labels = %v", rel.Labels)
	}
	if _, has := app.Labels[contracts.LabelRelease]; has {
		t.Fatal("BuildSpec's labels were modified")
	}
	// Everything else is the app's: normalise the listed differences and compare.
	rel.Name, rel.Entrypoint, rel.Cmd = app.Name, app.Entrypoint, app.Cmd
	rel.Aliases, rel.RestartPolicy, rel.LogConfig = app.Aliases, app.RestartPolicy, app.LogConfig
	delete(rel.Labels, contracts.LabelRelease)
	if !reflect.DeepEqual(rel, app) {
		t.Fatalf("release spec differs from the app spec beyond the listed fields\n got: %+v\nwant: %+v", rel, app)
	}
	// Hardened exactly like the app, writable or not.
	for _, ro := range []bool{true, false} {
		d.ReadOnlyRootfs = ro
		if p := dockerx.HardeningProblems(BuildReleaseSpec(d, nil, "1001:1001", "true"), !ro); len(p) != 0 {
			t.Fatalf("readonly=%v: %v", ro, p)
		}
	}
	// A root image user still ends as non-root, as for the app.
	if u := BuildReleaseSpec(d, nil, "root", "true").User; u != "1000:1000" {
		t.Fatalf("user = %q", u)
	}
}
