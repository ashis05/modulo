//go:build integration

package dockerx_test

import (
	"context"
	"encoding/json"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/ashis05/modulo/agent/internal/config"
	"github.com/ashis05/modulo/agent/internal/dockerx"
)

// dockerCLI runs the docker CLI (the test's own setup and inspection, not the code under test).
func dockerCLI(t *testing.T, stdin string, args ...string) (string, error) {
	t.Helper()
	cmd := exec.Command("docker", args...)
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	out, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

// TestConnectorOnRealDocker runs the real RunConnector against the local daemon
// with a dummy image that only sleeps. It needs the fixed network name
// modulo_connect to be free (or already on 10.201.0.0/24), and removes what it makes.
func TestConnectorOnRealDocker(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	d, err := dockerx.New()
	if err != nil {
		t.Skip("no docker client:", err)
	}
	defer d.Close()
	if err := d.Ping(ctx); err != nil {
		t.Skip("no docker daemon:", err)
	}

	existing, err := dockerCLI(t, "", "network", "inspect", dockerx.ConnectNetworkName, "--format", "{{range .IPAM.Config}}{{.Subnet}}{{end}}")
	preexisting := err == nil
	if preexisting && existing != dockerx.ConnectSubnet {
		t.Skipf("%s exists on %s, not ours to touch", dockerx.ConnectNetworkName, existing)
	}

	// A dummy "cloudflared": prints its arguments and sleeps. Locally built images
	// have no registry digest, but name@sha256:<image id> resolves on the containerd store.
	if out, err := dockerCLI(t, "FROM busybox:1.37.0\nENTRYPOINT [\"sh\",\"-c\",\"echo args: \\\"$@\\\"; exec sleep 300\",\"x\"]\n",
		"build", "-q", "-t", "modulo-dummy-cf:test", "-"); err != nil {
		t.Skip("cannot build the dummy image:", out)
	}
	id, err := dockerCLI(t, "", "image", "inspect", "modulo-dummy-cf:test", "--format", "{{.Id}}")
	if err != nil {
		t.Fatal(id)
	}
	image := "modulo-dummy-cf@" + id
	const name = "modulo-cf-testtest"
	t.Cleanup(func() {
		_ = d.RemoveConnector(context.Background(), name)
		if !preexisting {
			_, _ = dockerCLI(t, "", "network", "rm", dockerx.ConnectNetworkName)
		}
		_, _ = dockerCLI(t, "", "image", "rm", "-f", "modulo-dummy-cf:test")
	})
	spec := dockerx.ConnectorSpec{Name: name, Image: image, TunnelToken: config.NewSecret("sekret-token-value"), CfAccountID: "acct-test"}

	if !preexisting {
		// 1. Missing network: refuse.
		if err := d.RunConnector(ctx, spec); err == nil || !strings.Contains(err.Error(), "missing") {
			t.Fatalf("missing network: err = %v", err)
		}
		// 2. Wrong subnet: refuse.
		if out, err := dockerCLI(t, "", "network", "create", "--subnet", "10.203.0.0/24", dockerx.ConnectNetworkName); err != nil {
			t.Skip("cannot create the network:", out)
		}
		if err := d.RunConnector(ctx, spec); err == nil || !strings.Contains(err.Error(), "subnet") {
			t.Fatalf("wrong subnet: err = %v", err)
		}
		if _, err := dockerCLI(t, "", "network", "rm", dockerx.ConnectNetworkName); err != nil {
			t.Fatal(err)
		}
		// 3. The right network.
		if out, err := dockerCLI(t, "", "network", "create", "--subnet", dockerx.ConnectSubnet, dockerx.ConnectNetworkName); err != nil {
			t.Skip("cannot create the network (subnet busy?):", out)
		}
	}

	for i := 0; i < 2; i++ { // twice: the second replaces the first
		if err := d.RunConnector(ctx, spec); err != nil {
			t.Fatalf("RunConnector #%d: %v", i+1, err)
		}
	}
	if ok, err := d.ConnectorRunning(ctx, name); err != nil || !ok {
		t.Fatalf("ConnectorRunning = %v, %v", ok, err)
	}

	raw, err := dockerCLI(t, "", "inspect", name)
	if err != nil {
		t.Fatal(raw)
	}
	var got []struct {
		Config struct {
			User   string
			Env    []string
			Cmd    []string
			Labels map[string]string
		}
		HostConfig struct {
			CapDrop        []string
			SecurityOpt    []string
			ReadonlyRootfs bool
			Memory         int64
			PidsLimit      *int64
			PortBindings   map[string]any
			Binds          []string
			RestartPolicy  struct{ Name string }
		}
		NetworkSettings struct {
			Networks map[string]struct{ IPAddress string }
			Ports    map[string]any
		}
	}
	if err := json.Unmarshal([]byte(raw), &got); err != nil || len(got) != 1 {
		t.Fatalf("inspect: %v", err)
	}
	c := got[0]
	if c.Config.User != "65532:65532" || strings.Join(c.HostConfig.CapDrop, ",") != "ALL" ||
		!c.HostConfig.ReadonlyRootfs || c.HostConfig.Memory != 64<<20 ||
		c.HostConfig.PidsLimit == nil || *c.HostConfig.PidsLimit != 64 ||
		len(c.HostConfig.PortBindings) != 0 || len(c.HostConfig.Binds) != 0 ||
		c.HostConfig.RestartPolicy.Name != "unless-stopped" || c.Config.Labels["modulo.cf_account"] != "acct-test" {
		t.Fatalf("not hardened as specified: %s", raw)
	}
	if !strings.Contains(strings.Join(c.HostConfig.SecurityOpt, ","), "no-new-privileges") {
		t.Fatalf("no-new-privileges missing: %v", c.HostConfig.SecurityOpt)
	}
	if len(c.NetworkSettings.Networks) != 1 || c.NetworkSettings.Networks[dockerx.ConnectNetworkName].IPAddress == "" {
		t.Fatalf("networks = %+v, want only %s", c.NetworkSettings.Networks, dockerx.ConnectNetworkName)
	}
	if !strings.HasPrefix(c.NetworkSettings.Networks[dockerx.ConnectNetworkName].IPAddress, "10.201.0.") {
		t.Fatalf("address %q not in %s", c.NetworkSettings.Networks[dockerx.ConnectNetworkName].IPAddress, dockerx.ConnectSubnet)
	}
	if !strings.Contains(strings.Join(c.Config.Cmd, " "), "--metrics 127.0.0.1:") {
		t.Fatalf("cmd = %v", c.Config.Cmd)
	}
	// The token is in the environment only, and the dummy printed its arguments: the token is not among them.
	logs, _ := dockerCLI(t, "", "logs", name)
	if strings.Contains(logs, "sekret-token-value") || !strings.Contains(logs, "tunnel --no-autoupdate") {
		t.Fatalf("logs = %q", logs)
	}

	if err := d.RemoveConnector(ctx, name); err != nil {
		t.Fatal(err)
	}
	if ok, _ := d.ConnectorRunning(ctx, name); ok {
		t.Fatal("still running")
	}
	if err := d.RemoveConnector(ctx, name); err != nil {
		t.Fatalf("removing a missing connector must succeed: %v", err)
	}
}
