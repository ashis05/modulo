//go:build integration

package deploy

import (
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/ashis05/modulo/agent/internal/config"
	"github.com/ashis05/modulo/agent/internal/deps"
	"github.com/ashis05/modulo/agent/internal/dockerx"
)

// A deploy that hangs (here: a health probe that never answers) is stopped by
// DEPLOY_TIMEOUT, fails with a plain message, cleans up, and lets registry GC
// take the gate. Without the bound it would hold the gate for ever.
func TestHungDeployTimesOutAndReleasesTheGate(t *testing.T) {
	e := setup(t)
	gate := &deps.Gate{}
	cfg := config.Config{
		RegistryUser: "modulo", RegistryPassword: config.NewSecret("hunter2-registry"),
		TraefikContainer: "modulo-traefik-1", AppDomain: "platform.test", MaxDeploys: 2,
		DeployGrace: 30 * time.Second, DeployTimeout: 400 * time.Millisecond,
	}
	d := deps.Deps{Pool: e.pool, Q: e.q, Config: cfg, Log: slog.New(slog.DiscardHandler), Docker: e.docker, Gate: gate}
	e.rt = NewRuntime(d, Ports{Docker: e.docker, Router: e.router, Notifier: e.notif, Clock: e.clock, Images: e.images, StatePoll: 5 * time.Millisecond})

	hang := make(chan struct{})
	defer close(hang)
	e.docker.ProbeFunc = func(dockerx.ContainerSpec) (int, string, error) {
		<-hang // a real probe would be cut by its context; the deploy must not wait for it
		return 0, "", nil
	}
	id := e.deployment(t)
	start := time.Now()
	if err := e.run(id); err != nil {
		t.Fatalf("a timed out deploy is a handled failure, got %v", err)
	}
	if took := time.Since(start); took > 5*time.Second {
		t.Fatalf("the deploy took %s", took)
	}
	st, msg := e.status(t, id)
	if st != "failed" || !strings.Contains(msg, "took longer than") {
		t.Fatalf("status %s %q", st, msg)
	}
	if _, ok := e.docker.Containers[ContainerName("web", id)]; ok {
		t.Fatal("the app container was left behind")
	}
	if e.current(t) != "" || len(e.router.Routes) != 0 {
		t.Fatal("a timed out deploy changed what is live")
	}
	got := make(chan struct{})
	go func() { gate.Exclusive()(); close(got) }()
	select {
	case <-got:
	case <-time.After(2 * time.Second):
		t.Fatal("registry GC still cannot take the gate")
	}
}
