package dockerx

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/ashis05/modulo/agent/internal/config"
)

func goodSpec() ContainerSpec {
	return ContainerSpec{
		Name: "app", Image: "i", User: "1000:1000", CapDrop: []string{"ALL"}, NoNewPrivileges: true,
		ReadOnly: true, PidsLimit: 256, Memory: 256 << 20, NanoCPUs: 500_000_000,
		Network: NetworkName("p1"), LogConfig: LogConfig{Type: "json-file"},
	}
}

func TestHardeningProblems(t *testing.T) {
	if p := HardeningProblems(goodSpec(), false); len(p) != 0 {
		t.Fatalf("good spec has problems: %v", p)
	}
	for name, mut := range map[string]func(*ContainerSpec){
		"root":      func(s *ContainerSpec) { s.User = "0:0" },
		"empty":     func(s *ContainerSpec) { s.User = "" },
		"rootname":  func(s *ContainerSpec) { s.User = "root" },
		"caps":      func(s *ContainerSpec) { s.CapDrop = nil },
		"nnp":       func(s *ContainerSpec) { s.NoNewPrivileges = false },
		"rw":        func(s *ContainerSpec) { s.ReadOnly = false },
		"pids":      func(s *ContainerSpec) { s.PidsLimit = 0 },
		"mem":       func(s *ContainerSpec) { s.Memory = 0 },
		"cpu":       func(s *ContainerSpec) { s.NanoCPUs = 0 },
		"internal":  func(s *ContainerSpec) { s.Network = "modulo_internal" },
		"nonet":     func(s *ContainerSpec) { s.Network = "" },
		"mount":     func(s *ContainerSpec) { s.Mounts = []Mount{{Source: "/", Target: "/h"}} },
		"nologging": func(s *ContainerSpec) { s.LogConfig = LogConfig{} },
	} {
		s := goodSpec()
		mut(&s)
		if len(HardeningProblems(s, false)) == 0 {
			t.Errorf("%s: not flagged", name)
		}
	}
	s := goodSpec()
	s.ReadOnly = false
	if p := HardeningProblems(s, true); len(p) != 0 {
		t.Errorf("writable root allowed by toggle, got %v", p)
	}
	if IsRootUser("1000") || !IsRootUser("00") {
		t.Error("IsRootUser")
	}
}

func TestProjectSubnet(t *testing.T) {
	if s, err := ProjectSubnet(7); err != nil || s != "10.200.7.0/24" {
		t.Fatalf("%q %v", s, err)
	}
	for _, i := range []int{0, 255, -1} {
		if _, err := ProjectSubnet(i); err == nil {
			t.Errorf("%d accepted", i)
		}
	}
}

func TestFakeNetworksAndContainers(t *testing.T) {
	ctx := context.Background()
	f := &Fake{}
	created, err := f.EnsureNetwork(ctx, NetworkSpec{ProjectID: "p1", SubnetIndex: 1})
	if err != nil || !created {
		t.Fatalf("first ensure: %v %v", created, err)
	}
	if created, _ = f.EnsureNetwork(ctx, NetworkSpec{ProjectID: "p1", SubnetIndex: 1}); created {
		t.Fatal("second ensure should not create")
	}
	if err := f.ConnectNetwork(ctx, "traefik", NetworkName("p1")); err != nil {
		t.Fatal(err)
	}
	spec := goodSpec()
	spec.Labels = map[string]string{"modulo.app": "a1"}
	if _, err := f.CreateAndStart(ctx, spec); err != nil {
		t.Fatal(err)
	}
	if _, err := f.CreateAndStart(ctx, spec); err == nil {
		t.Fatal("duplicate name accepted")
	}
	if got, _ := f.ListByLabel(ctx, map[string]string{"modulo.app": "a1"}); len(got) != 1 {
		t.Fatalf("ListByLabel: %v", got)
	}
	_ = f.Stop(ctx, "app", 0)
	if st, _ := f.InspectState(ctx, "app"); !st.Exists || st.Running {
		t.Fatalf("state after stop: %+v", st)
	}
	if st, _ := f.InspectState(ctx, "gone"); st.Exists {
		t.Fatal("missing container exists")
	}
	if n := len(f.CallsTo("CreateAndStart")); n != 2 || !strings.HasPrefix(f.Calls[0], "EnsureNetwork") {
		t.Fatalf("calls: %v", f.Calls)
	}
}

func TestConnectorSpecIsHardened(t *testing.T) {
	s := ConnectorSpec{Name: "modulo-cf-01234567", Image: "cloudflare/cloudflared@sha256:" + strings.Repeat("a", 64),
		TunnelToken: config.NewSecret("tok"), CfAccountID: "acct"}.Hardened()
	if p := ConnectorHardeningProblems(s); len(p) != 0 {
		t.Fatalf("problems: %v", p)
	}
	if len(s.Mounts) != 0 || s.Network != "modulo_connect" {
		t.Fatalf("spec: %+v", s)
	}
	for _, n := range []string{"modulo_internal", "modulo_edge"} {
		s.Network = n
		if len(ConnectorHardeningProblems(s)) == 0 {
			t.Fatalf("%s must be flagged", n)
		}
	}
	s.Network = "modulo_connect"
	if !strings.Contains(strings.Join(s.Cmd, " "), "--metrics 127.0.0.1:") {
		t.Fatalf("metrics must be loopback only: %v", s.Cmd)
	}
	bad := &Fake{ConnectNetworkProblem: "network modulo_connect is missing"}
	if err := bad.RunConnector(context.Background(), ConnectorSpec{Name: "modulo-cf-y", Image: "i@sha256:" + strings.Repeat("b", 64), TunnelToken: config.NewSecret("t")}); err == nil {
		t.Fatal("a missing network must refuse")
	}
	f := &Fake{}
	if err := f.RunConnector(context.Background(), ConnectorSpec{Name: "modulo-cf-x", Image: "i@sha256:" + strings.Repeat("b", 64), TunnelToken: config.NewSecret("t")}); err != nil {
		t.Fatal(err)
	}
	if ok, _ := f.ConnectorRunning(context.Background(), "modulo-cf-x"); !ok {
		t.Fatal("not running")
	}
	_ = f.RemoveConnector(context.Background(), "modulo-cf-x")
	if ok, _ := f.ConnectorRunning(context.Background(), "modulo-cf-x"); ok {
		t.Fatal("still running")
	}
}

// The fake's RunOneShotStream records the call, feeds the writer and surfaces a
// writer failure the way the real one does.
func TestFakeRunOneShotStream(t *testing.T) {
	f := &Fake{}
	f.OneShotStreamFunc = func(_ context.Context, call FakeOneShot, out io.Writer) (int, error) {
		_, err := out.Write(append([]byte("got:"), call.Stdin...))
		return 3, err
	}
	var buf strings.Builder
	code, err := f.RunOneShotStream(context.Background(), ContainerSpec{Name: "x"}, strings.NewReader("in"), &buf, time.Second)
	if err != nil || code != 3 || buf.String() != "got:in" {
		t.Fatalf("%q %d %v", buf.String(), code, err)
	}
	if len(f.OneShotStreamCalls) != 1 || string(f.OneShotStreamCalls[0].Stdin) != "in" {
		t.Fatalf("calls: %+v", f.OneShotStreamCalls)
	}
	bad := errors.New("closed")
	_, err = f.RunOneShotStream(context.Background(), ContainerSpec{Name: "y"}, nil, errWriter{bad}, time.Second)
	if !errors.Is(err, ErrOneShotWrite) || !errors.Is(err, bad) {
		t.Fatalf("err = %v", err)
	}
	if _, err := f.RunOneShotStream(context.Background(), ContainerSpec{Name: "z"}, nil, io.Discard, 0); err == nil {
		t.Fatal("zero deadline must be refused")
	}
}

type errWriter struct{ err error }

func (w errWriter) Write([]byte) (int, error) { return 0, w.err }
