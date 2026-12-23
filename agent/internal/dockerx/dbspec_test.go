package dockerx

import (
	"strings"
	"testing"

	"github.com/ashis05/modulo/contracts"
)

func goodDB() ContainerSpec {
	return ContainerSpec{
		Name: "modulo-db-0a1b2c3d", Image: "postgres:18-alpine@sha256:x", User: "70:70",
		CapDrop: []string{"ALL"}, NoNewPrivileges: true, ReadOnly: true,
		PidsLimit: 200, Memory: 512 << 20, NanoCPUs: 1_000_000_000,
		Network: NetworkName("p1"), Aliases: []string{"main", "modulo-db-0a1b2c3d"},
		Labels: map[string]string{
			contracts.LabelProject: "p1", contracts.LabelDatabase: "d1", contracts.LabelKind: contracts.KindDatabase,
		},
		LogConfig:     LogConfig{Type: "json-file"},
		RestartPolicy: "unless-stopped",
		Mounts:        []Mount{{Source: "modulo-dbdata-0a1b2c3d", Target: "/var/lib/postgresql"}},
	}
}

func goodHelper() ContainerSpec {
	return ContainerSpec{
		Name: "modulo-dbq-x", Image: "ghcr.io/ashis05/modulo-dbq@sha256:x", User: "65532:65532",
		CapDrop: []string{"ALL"}, NoNewPrivileges: true, ReadOnly: true,
		PidsLimit: HelperPids, Memory: HelperMemory, NanoCPUs: HelperNanoCPUs,
		Network: NetworkName("p1"), Labels: map[string]string{contracts.LabelDbq: "1"},
		LogConfig: LogConfig{Type: "json-file"}, AutoRemove: true,
	}
}

func goodDump() ContainerSpec {
	return DumpHelperSpec("modulo-dump-x", "postgres:18-alpine@sha256:x", "70:70", NetworkName("p1"),
		[]string{"sh", "-c", "exec pg_dump"})
}

func goodGateway() ContainerSpec {
	return ContainerSpec{
		Name: "modulo-dbgate-x", Image: "ghcr.io/ashis05/modulo-dbgate@sha256:x", User: "65532:65532",
		CapDrop: []string{"ALL"}, NoNewPrivileges: true, ReadOnly: true,
		PidsLimit: GatewayPids, Memory: GatewayMemory, NanoCPUs: GatewayNanoCPUs,
		Network: NetworkName("p1"), LogConfig: LogConfig{Type: "json-file"}, RestartPolicy: "unless-stopped",
		Mounts: []Mount{{Source: "modulo-dbgate-grants", Target: "/grants", ReadOnly: true, Subpath: "x"}},
		Env:    []string{"ACCESS_AUD=abc"},
	}
}

func TestGoodSpecsHaveNoProblems(t *testing.T) {
	if p := DatabaseHardeningProblems(goodDB(), "/var/lib/postgresql"); len(p) != 0 {
		t.Fatalf("database: %v", p)
	}
	if p := HelperHardeningProblems(goodHelper()); len(p) != 0 {
		t.Fatalf("helper: %v", p)
	}
	if p := GatewayHardeningProblems(goodGateway()); len(p) != 0 {
		t.Fatalf("gateway: %v", p)
	}
	if p := DumpHelperHardeningProblems(goodDump()); len(p) != 0 {
		t.Fatalf("dump helper: %v", p)
	}
}

// The golden spec of the dump helper: the numbers and flags that make it a
// hardened one-shot. A change here is a security review item.
func TestDumpHelperSpecGolden(t *testing.T) {
	s := goodDump()
	if s.User != "70:70" || s.Image != "postgres:18-alpine@sha256:x" || s.Network != "proj_p1" {
		t.Fatalf("identity: %+v", s)
	}
	if len(s.CapDrop) != 1 || s.CapDrop[0] != "ALL" || !s.NoNewPrivileges || !s.ReadOnly {
		t.Fatalf("hardening: %+v", s)
	}
	if s.Memory != 128<<20 || s.PidsLimit != 64 || s.NanoCPUs != 500_000_000 {
		t.Fatalf("limits: mem %d pids %d cpu %d", s.Memory, s.PidsLimit, s.NanoCPUs)
	}
	if o := s.Tmpfs["/tmp"]; o != "size=16m,noexec,nosuid,nodev,mode=1777" || len(s.Tmpfs) != 1 {
		t.Fatalf("tmpfs: %v", s.Tmpfs)
	}
	if s.LogConfig.Type != "none" || !s.AutoRemove || len(s.Mounts) != 0 || len(s.Env) != 0 {
		t.Fatalf("log/remove/mounts/env: %+v", s)
	}
	if len(s.Labels) != 1 || s.Labels[contracts.LabelDump] != "1" {
		t.Fatalf("labels: %v", s.Labels)
	}
}

func TestDumpHelperHardeningProblems(t *testing.T) {
	tests := []struct {
		name string
		mut  func(*ContainerSpec)
		want string
	}{
		{"root", func(s *ContainerSpec) { s.User = "0:0" }, "root"},
		{"no group", func(s *ContainerSpec) { s.User = "70" }, "uid:gid"},
		{"caps", func(s *ContainerSpec) { s.CapDrop = nil }, "cap drop"},
		{"nnp", func(s *ContainerSpec) { s.NoNewPrivileges = false }, "no-new-privileges"},
		{"writable", func(s *ContainerSpec) { s.ReadOnly = false }, "writable"},
		{"internal network", func(s *ContainerSpec) { s.Network = "modulo_internal" }, "project network"},
		{"mount", func(s *ContainerSpec) { s.Mounts = []Mount{{Source: "v", Target: "/x"}} }, "mounts"},
		{"env", func(s *ContainerSpec) { s.Env = []string{"PGPASSWORD=x"} }, "env"},
		{"exec tmpfs", func(s *ContainerSpec) { s.Tmpfs["/tmp"] = "size=16m" }, "noexec"},
		{"big tmpfs", func(s *ContainerSpec) { s.Tmpfs["/tmp"] = "size=1g,noexec" }, "noexec"},
		{"pids", func(s *ContainerSpec) { s.PidsLimit = 0 }, "pids"},
		{"memory", func(s *ContainerSpec) { s.Memory = 1 << 30 }, "memory"},
		{"cpu", func(s *ContainerSpec) { s.NanoCPUs = 0 }, "cpu"},
		{"log kept", func(s *ContainerSpec) { s.LogConfig = LogConfig{Type: "json-file"} }, "log driver"},
		{"no label", func(s *ContainerSpec) {
			delete(s.Labels, contracts.LabelDump)
			delete(s.Labels, contracts.LabelDump)
		}, "modulo.dump"},
		{"app label", func(s *ContainerSpec) { s.Labels[contracts.LabelApp] = "a" }, "modulo.app"},
		{"restart", func(s *ContainerSpec) { s.RestartPolicy = "always" }, "restart"},
		{"no auto remove", func(s *ContainerSpec) { s.AutoRemove = false }, "auto-remove"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := goodDump()
			tt.mut(&s)
			p := strings.Join(DumpHelperHardeningProblems(s), "; ")
			if !strings.Contains(p, tt.want) {
				t.Fatalf("problems %q do not mention %q", p, tt.want)
			}
		})
	}
}

func TestDatabaseHardeningProblems(t *testing.T) {
	tests := []struct {
		name string
		mut  func(*ContainerSpec)
		want string
	}{
		{"root", func(s *ContainerSpec) { s.User = "0:0" }, "non-root"},
		{"user without group", func(s *ContainerSpec) { s.User = "70" }, "non-root"},
		{"caps", func(s *ContainerSpec) { s.CapDrop = nil }, "cap drop"},
		{"nnp", func(s *ContainerSpec) { s.NoNewPrivileges = false }, "no-new-privileges"},
		{"writable root", func(s *ContainerSpec) { s.ReadOnly = false }, "writable"},
		{"pids", func(s *ContainerSpec) { s.PidsLimit = 0 }, "pids"},
		{"memory", func(s *ContainerSpec) { s.Memory = 0 }, "memory"},
		{"cpu", func(s *ContainerSpec) { s.NanoCPUs = 0 }, "cpu"},
		{"internal network", func(s *ContainerSpec) { s.Network = "modulo_internal" }, "project network"},
		{"app label", func(s *ContainerSpec) { s.Labels[contracts.LabelApp] = "a" }, "modulo.app"},
		{"deployment label", func(s *ContainerSpec) { s.Labels[contracts.LabelDeployment] = "a" }, "modulo.deployment"},
		{"no database label", func(s *ContainerSpec) { delete(s.Labels, contracts.LabelDatabase) }, "modulo.database is missing"},
		{"wrong kind", func(s *ContainerSpec) { s.Labels[contracts.LabelKind] = "app" }, "modulo.kind"},
		{"no mounts", func(s *ContainerSpec) { s.Mounts = nil }, "mounts"},
		{"two mounts", func(s *ContainerSpec) { s.Mounts = append(s.Mounts, Mount{Source: "v", Target: "/x"}) }, "mounts"},
		{"bind mount", func(s *ContainerSpec) { s.Mounts[0].Source = "/srv/data" }, "named volume"},
		{"read-only data", func(s *ContainerSpec) { s.Mounts[0].ReadOnly = true }, "read-only"},
		{"wrong target", func(s *ContainerSpec) { s.Mounts[0].Target = "/var/lib/postgresql/data" }, "table path"},
		{"restart", func(s *ContainerSpec) { s.RestartPolicy = "" }, "restart"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := goodDB()
			s.Labels = map[string]string{contracts.LabelProject: "p1", contracts.LabelDatabase: "d1", contracts.LabelKind: contracts.KindDatabase}
			s.Mounts = append([]Mount(nil), s.Mounts...)
			tt.mut(&s)
			p := DatabaseHardeningProblems(s, "/var/lib/postgresql")
			if !strings.Contains(strings.Join(p, "; "), tt.want) {
				t.Fatalf("problems %v, want one containing %q", p, tt.want)
			}
		})
	}
	if p := DatabaseHardeningProblems(goodDB(), ""); len(p) == 0 {
		t.Fatal("an empty table path must be a problem")
	}
}

func TestHelperAndGatewayProblems(t *testing.T) {
	h := goodHelper()
	h.Mounts = []Mount{{Source: "v", Target: "/x"}}
	h.Env = []string{"PW=x"}
	h.Network = "modulo_internal"
	h.AutoRemove = false
	h.Labels = nil
	got := strings.Join(HelperHardeningProblems(h), "; ")
	for _, w := range []string{"mounts", "env", "project network", "auto-remove", "modulo.dbq"} {
		if !strings.Contains(got, w) {
			t.Errorf("helper problems %q missing %q", got, w)
		}
	}
	g := goodGateway()
	g.Mounts = []Mount{{Source: "/var/run/docker.sock", Target: "/s"}}
	g.Env = []string{"DB_PASSWORD=x"}
	g.Memory = 64 << 20
	got = strings.Join(GatewayHardeningProblems(g), "; ")
	for _, w := range []string{"named volume", "writable", "subpath", "secret", "memory"} {
		if !strings.Contains(got, w) {
			t.Errorf("gateway problems %q missing %q", got, w)
		}
	}
}

func TestFakeVolumesAndKeepVolumes(t *testing.T) {
	ctx := t.Context()
	f := &Fake{}
	lbl := map[string]string{contracts.LabelDatabase: "d1"}
	if err := f.EnsureVolume(ctx, "v1", lbl); err != nil {
		t.Fatal(err)
	}
	if ok, _ := f.VolumeExists(ctx, "v1"); !ok {
		t.Fatal("volume missing")
	}
	if err := f.RemoveVolume(ctx, "v1", map[string]string{contracts.LabelDatabase: "other"}); err == nil {
		t.Fatal("RemoveVolume must refuse a label mismatch")
	}
	f.Networks = map[string]NetworkSpec{NetworkName("p1"): {}}
	s := goodDB()
	s.Mounts[0].Source = "v1"
	if _, err := f.CreateAndStart(ctx, s); err != nil {
		t.Fatal(err)
	}
	if err := f.RemoveKeepVolumes(ctx, s.Name); err != nil {
		t.Fatal(err)
	}
	if ok, _ := f.VolumeExists(ctx, "v1"); !ok || len(f.VolumesRemovedByRemove) != 0 {
		t.Fatal("RemoveKeepVolumes must keep the volume")
	}
	if _, err := f.CreateAndStart(ctx, s); err != nil {
		t.Fatal(err)
	}
	if err := f.Remove(ctx, s.Name); err != nil {
		t.Fatal(err)
	}
	if len(f.VolumesRemovedByRemove) != 1 {
		t.Fatal("the Fake must record that Remove dropped the volume")
	}
	if err := f.RemoveVolume(ctx, "gone", lbl); err != nil {
		t.Fatalf("missing volume is success: %v", err)
	}
}
