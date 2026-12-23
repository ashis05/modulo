package dockerx

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"regexp"
	"strings"

	"github.com/ashis05/modulo/agent/internal/config"
	"github.com/ashis05/modulo/agent/internal/runtimenames"
)

// ConnectorSpec is a Mode 2 cloudflared connector. It
// carries only what varies; the hardening is fixed by Hardened() so a caller
// cannot weaken it, and ConnectorHardeningProblems checks any built spec.
type ConnectorSpec struct {
	// Name is "modulo-cf-<first 8 of cf_account id>".
	Name string
	// Image is pinned by digest (name@sha256:...).
	Image string
	// TunnelToken becomes TUNNEL_TOKEN; it prints as [redacted].
	TunnelToken config.Secret
	// CfAccountID is the cf_accounts.id, set as the modulo.cf_account label.
	CfAccountID string
}

// The connector's fixed settings.
const (
	ConnectorUser      = "65532:65532"
	ConnectorMemory    = 64 << 20
	ConnectorPids      = 64
	ConnectorNanoCPUs  = 500_000_000
	ConnectorLabelAcct = "modulo.cf_account"
)

// ConnectNetworkName is the DEFAULT name of the compose network shared only by
// Traefik and the connectors; ConnectNetwork() is the name in force
// (CONNECT_NETWORK). ConnectSubnet is checked on whichever name is used and
// is named in deploy/firewall/modulo-firewall.nft; keep the three in step.
const (
	ConnectNetworkName = "modulo_connect"
	ConnectSubnet      = "10.201.0.0/24"
	// ConnectorMetrics is the cloudflared metrics listener. Loopback only, so one
	// connector cannot reach another's (they share an L2 network).
	ConnectorMetrics = "127.0.0.1:20241"
)

// ConnectNetwork is the connect network's name in force (CONNECT_NETWORK).
func ConnectNetwork() string { return runtimenames.Get().ConnectNetwork }

// Hardened is the ContainerSpec for the connector: non-root, cap-drop ALL,
// no-new-privileges, read-only rootfs, 64 MB, pids 64, only modulo_connect, no
// published port, restart unless-stopped, `tunnel --no-autoupdate run`.
func (c ConnectorSpec) Hardened() ContainerSpec {
	return ContainerSpec{
		Name:            c.Name,
		Image:           c.Image,
		Cmd:             []string{"tunnel", "--no-autoupdate", "--metrics", ConnectorMetrics, "run"},
		User:            ConnectorUser,
		CapDrop:         []string{"ALL"},
		NoNewPrivileges: true,
		ReadOnly:        true,
		PidsLimit:       ConnectorPids,
		Memory:          ConnectorMemory,
		NanoCPUs:        ConnectorNanoCPUs,
		Network:         ConnectNetwork(),
		Labels:          map[string]string{ConnectorLabelAcct: c.CfAccountID},
		Env:             []string{"TUNNEL_TOKEN=" + c.TunnelToken.Value()},
		LogConfig:       LogConfig{Type: "json-file", Config: map[string]string{"max-size": "5m", "max-file": "2"}},
		RestartPolicy:   "unless-stopped",
	}
}

// ConnectorHardeningProblems lists what is wrong with a connector spec; empty means fine.
func ConnectorHardeningProblems(s ContainerSpec) []string {
	var p []string
	// The generic check wants a project network; the connector's only network is modulo_connect.
	for _, m := range HardeningProblems(s, false) {
		if !strings.Contains(m, "project network") {
			p = append(p, m)
		}
	}
	if s.Network != ConnectNetwork() {
		p = append(p, fmt.Sprintf("network is %q, want %q only", s.Network, ConnectNetwork()))
	}
	if s.Memory != ConnectorMemory {
		p = append(p, "memory limit is not 64 MB")
	}
	if s.RestartPolicy != "unless-stopped" {
		p = append(p, "restart policy is not unless-stopped")
	}
	if len(s.Mounts) != 0 {
		p = append(p, "connector must have no mounts")
	}
	return p
}

// connectorDigestRe is the only kind of image reference a connector may use.
var connectorDigestRe = regexp.MustCompile(`^[^\s@]+@sha256:[0-9a-f]{64}$`)

// RunConnector pulls the image if it is not here, then creates and starts
// spec.Hardened(), replacing a container of the same name. The tunnel token
// is passed only as TUNNEL_TOKEN in the container's environment (visible to
// docker.sock holders, which is the agent alone); it is never in the command
// line, a label or an error from here.
func (c *Client) RunConnector(ctx context.Context, spec ConnectorSpec) error {
	if !connectorDigestRe.MatchString(spec.Image) {
		return errors.New("the connector image must be pinned by digest (name@sha256:<64 hex>)")
	}
	if !spec.TunnelToken.IsSet() {
		return errors.New("the connector has no tunnel token")
	}
	hardened := spec.Hardened()
	if problems := ConnectorHardeningProblems(hardened); len(problems) > 0 {
		return fmt.Errorf("connector spec is not hardened: %s", strings.Join(problems, "; "))
	}
	// Refuse to start on a missing or mis-addressed network: the host firewall
	// names 10.201.0.0/24, so a connector anywhere else would be unfiltered.
	want := netip.MustParsePrefix(ConnectSubnet)
	exists, err := c.checkNetwork(ctx, ConnectNetwork(), want)
	if err != nil {
		return fmt.Errorf("connector network: %w (the host firewall only covers %s)", err, ConnectSubnet)
	}
	if !exists {
		return fmt.Errorf("network %s is missing: run `docker compose up -d` on the host so it is created on %s", ConnectNetwork(), ConnectSubnet)
	}
	token := spec.TunnelToken.Value()
	if _, err := c.c.ImageInspect(ctx, spec.Image); err != nil {
		if err := c.PullImage(ctx, spec.Image, PullAuth{}); err != nil {
			return scrub(err, token)
		}
	}
	if err := c.Remove(ctx, spec.Name); err != nil {
		return scrub(err, token)
	}
	if _, err := c.CreateAndStart(ctx, hardened); err != nil {
		return scrub(err, token)
	}
	return nil
}

// RemoveConnector force-removes the connector. Missing is success.
func (c *Client) RemoveConnector(ctx context.Context, name string) error {
	return c.Remove(ctx, name)
}

// ConnectorRunning reports whether the named connector is running.
func (c *Client) ConnectorRunning(ctx context.Context, name string) (bool, error) {
	st, err := c.InspectState(ctx, name)
	if err != nil {
		return false, err
	}
	return st.Exists && st.Running, nil
}
