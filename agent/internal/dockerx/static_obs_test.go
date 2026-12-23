package dockerx

import (
	"regexp"
	"strings"
	"testing"
)

// serviceBlock returns the text of one compose service (from "  name:" to the next service).
func serviceBlock(t *testing.T, compose, name string) string {
	t.Helper()
	lines := strings.Split(compose, "\n")
	var out []string
	in := false
	svc := regexp.MustCompile(`^  [a-z][a-z0-9-]*:\s*$`)
	for _, l := range lines {
		if l == "  "+name+":" {
			in = true
			continue
		}
		if in && (svc.MatchString(l) || (l != "" && !strings.HasPrefix(l, " "))) {
			break
		}
		if in {
			out = append(out, l)
		}
	}
	if len(out) == 0 {
		t.Fatalf("service %q not found in deploy/compose.yml", name)
	}
	return strings.Join(out, "\n")
}

// The panel gets no Loki or Prometheus setting and no
// monitoring network; the agent's networks do not change beyond modulo_storage (it attaches itself at
// runtime), so a missing monitoring stack can never stop `docker compose up`.
func TestComposeKeepsMonitoringOffThePanelAndOutOfCompose(t *testing.T) {
	compose := read(t, "deploy/compose.yml")
	panel := serviceBlock(t, compose, "panel")
	for _, bad := range []string{"LOKI", "PROMETHEUS", "monitoring", "MONITORING", "OBS_"} {
		if strings.Contains(panel, bad) {
			t.Errorf("the panel service mentions %q", bad)
		}
	}
	agent := serviceBlock(t, compose, "agent")
	if !regexp.MustCompile(`networks:\s*\[modulo_internal, modulo_build, modulo_registry, modulo_storage\]`).MatchString(agent) {
		t.Error("the agent's networks changed; it must join the monitoring network at runtime, not in compose")
	}
	for _, want := range []string{"LOKI_URL: ${LOKI_URL:-}", "PROMETHEUS_URL: ${PROMETHEUS_URL:-}"} {
		if !strings.Contains(agent, want) {
			t.Errorf("the agent service lacks %q (the default must be empty = off)", want)
		}
	}
	// No other service, network or volume may mention the monitoring network in code (comments are fine).
	for _, l := range strings.Split(compose, "\n") {
		code, _, _ := strings.Cut(l, "#")
		if strings.Contains(code, "monitoring") && !strings.Contains(code, "MONITORING_NETWORK") {
			t.Errorf("compose names the monitoring network outside the agent's env default: %q", strings.TrimSpace(l))
		}
	}
}

// Garage sits on modulo_storage only, and that network is internal.
func TestGarageOnlyOnInternalStorageNetwork(t *testing.T) {
	compose := read(t, "deploy/compose.yml")
	garage := serviceBlock(t, compose, "garage")
	if !regexp.MustCompile(`(?m)^\s+networks:\s*\[modulo_storage\]\s*$`).MatchString(garage) {
		t.Error("garage must be on modulo_storage only")
	}
	if strings.Contains(garage, "ports:") {
		t.Error("garage must not publish ports")
	}
	i := strings.Index(compose, "\n  modulo_storage:\n")
	if i < 0 || !strings.Contains(compose[i:min(len(compose), i+300)], "internal: true") {
		t.Error("modulo_storage must be internal: true")
	}
}
