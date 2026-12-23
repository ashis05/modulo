package platform

import (
	"context"
	"testing"

	"github.com/ashis05/modulo/agent/internal/config"
	"github.com/ashis05/modulo/agent/internal/deps"
	"github.com/ashis05/modulo/agent/internal/dockerx"
)

// The sampler joins the monitoring network as the container named by
// OBS_SELF_CONTAINER, like the history and metrics handlers do.
func TestSamplerReconnectUsesObsSelfContainer(t *testing.T) {
	f := &dockerx.Fake{Networks: map[string]dockerx.NetworkSpec{"monitoring_monitoring": {}}}
	d := deps.Deps{Docker: f, Config: config.Config{MonitoringNetwork: "monitoring_monitoring", ObsSelfContainer: "modulo-agent-1"}}
	re := reconnectFor(d)
	if re == nil {
		t.Fatal("no reconnect function")
	}
	if err := re(context.Background()); err != nil {
		t.Fatal(err)
	}
	calls := f.CallsTo("ConnectNetwork")
	if len(calls) != 1 || calls[0] != "ConnectNetwork modulo-agent-1 monitoring_monitoring" {
		t.Fatalf("calls: %q", calls)
	}
	if reconnectFor(deps.Deps{}) != nil {
		t.Fatal("no Docker, no reconnect")
	}
}
