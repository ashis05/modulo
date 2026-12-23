//go:build integration

package dockerx_test

import (
	"context"
	"math/rand/v2"
	"strings"
	"testing"
	"time"

	"github.com/ashis05/modulo/agent/internal/config"
	"github.com/ashis05/modulo/agent/internal/dockerx"
	"github.com/google/uuid"
)

// busybox is pulled once and kept; the test skips if there is no daemon.
const busybox = "busybox:1.37.0"

func hardened(name, image, network string) dockerx.ContainerSpec {
	return dockerx.ContainerSpec{
		Name: name, Image: image, User: "65534:65534",
		CapDrop: []string{"ALL"}, NoNewPrivileges: true, ReadOnly: true,
		PidsLimit: 32, Memory: 32 << 20, NanoCPUs: 100_000_000,
		Network: network, Labels: map[string]string{"modulo.test": "1"},
		LogConfig:  dockerx.LogConfig{Type: "json-file", Config: map[string]string{"max-size": "1m", "max-file": "1"}},
		AutoRemove: true,
	}
}

func TestDockerNetworkContainerAndProbe(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	d, err := dockerx.New()
	if err != nil {
		t.Skip("no docker client:", err)
	}
	defer d.Close()
	if err := d.Ping(ctx); err != nil {
		t.Skip("no docker daemon:", err)
	}
	if err := d.PullImage(ctx, busybox, dockerx.PullAuth{Password: config.NewSecret("")}); err != nil {
		t.Skip("cannot pull busybox:", err)
	}

	project := uuid.NewString()
	// Disjoint from the deploy package's range (240-253): packages run in parallel.
	idx := 200 + rand.IntN(30)
	spec := dockerx.NetworkSpec{ProjectID: project, SubnetIndex: idx}
	net := dockerx.NetworkName(project)
	name := "modulo-test-" + project[:8]
	t.Cleanup(func() {
		bg := context.Background()
		_ = d.Remove(bg, name)
		_ = d.Remove(bg, name+"-probe")
		_ = d.RemoveNetwork(bg, net)
	})

	created, err := d.EnsureNetwork(ctx, spec)
	if err != nil || !created {
		t.Fatalf("first EnsureNetwork = %v, %v", created, err)
	}
	created, err = d.EnsureNetwork(ctx, spec)
	if err != nil || created {
		t.Fatalf("second EnsureNetwork = %v, %v (want idempotent)", created, err)
	}

	app := hardened(name, busybox, net)
	app.AutoRemove = false
	app.Aliases = []string{name}
	app.Cmd = []string{"sh", "-c", "nc -lk -p 8080 -e echo ok"}
	app.RestartPolicy = "unless-stopped"
	app.Tmpfs = map[string]string{"/tmp": "size=8m,noexec,nosuid"}
	id, err := d.CreateAndStart(ctx, app)
	if err != nil || id == "" {
		t.Fatalf("CreateAndStart: %v", err)
	}
	st, err := d.InspectState(ctx, name)
	if err != nil || !st.Exists || !st.Running {
		t.Fatalf("state = %+v, %v", st, err)
	}
	infos, err := d.ListByLabel(ctx, map[string]string{"modulo.test": "1"})
	if err != nil || len(infos) != 1 || infos[0].Name != name {
		t.Fatalf("ListByLabel = %+v, %v", infos, err)
	}

	// A second connect is success (already connected through the spec).
	if err := d.ConnectNetwork(ctx, name, net); err != nil {
		t.Fatalf("ConnectNetwork: %v", err)
	}

	// The probe resolves the app by name on the project network.
	probe := hardened(name+"-probe", busybox, net)
	probe.Cmd = []string{"nc", "-z", "-w", "3", name, "8080"}
	probe.Labels["modulo.probe"] = "1"
	code, logs, err := d.RunProbe(ctx, probe)
	if err != nil || code != 0 {
		t.Fatalf("probe = %d, %q, %v", code, logs, err)
	}
	probe.Cmd = []string{"sh", "-c", "echo nope; exit 3"}
	code, logs, err = d.RunProbe(ctx, probe)
	if err != nil || code != 3 || !strings.Contains(logs, "nope") {
		t.Fatalf("failing probe = %d, %q, %v", code, logs, err)
	}

	if err := d.Stop(ctx, name, 2*time.Second); err != nil {
		t.Fatal(err)
	}
	if err := d.Remove(ctx, name); err != nil {
		t.Fatal(err)
	}
	if err := d.Remove(ctx, name); err != nil {
		t.Fatalf("removing a missing container must succeed: %v", err)
	}
	if st, _ := d.InspectState(ctx, name); st.Exists {
		t.Fatal("container still exists")
	}
	if err := d.RemoveNetwork(ctx, net); err != nil {
		t.Fatal(err)
	}
}
