package config

import (
	"strings"
	"testing"
)

func TestObsConfigOffByDefaultAndValidated(t *testing.T) {
	vars, files := base()
	c, err := Load(env(vars, files))
	if err != nil {
		t.Fatal(err)
	}
	if c.LokiURL != "" || c.PrometheusURL != "" || c.ObsConfigured() {
		t.Fatal("observability must be off when the URLs are unset")
	}
	if c.MonitoringNetwork != "monitoring_monitoring" || c.ObsSelfContainer != "" {
		t.Fatalf("defaults wrong: %q %q", c.MonitoringNetwork, c.ObsSelfContainer)
	}

	vars["LOKI_URL"] = "http://loki:3100/"
	vars["PROMETHEUS_URL"] = "http://prometheus:9090"
	vars["OBS_SELF_CONTAINER"] = "modulo-agent-1"
	vars["OBS_HOST_LABEL"] = "testhost"
	c, err = Load(env(vars, files))
	if err != nil {
		t.Fatal(err)
	}
	if c.LokiURL != "http://loki:3100" || c.PrometheusURL != "http://prometheus:9090" || !c.ObsConfigured() || c.ObsSelfContainer != "modulo-agent-1" {
		t.Fatalf("parsed wrong: %+v", c)
	}

	for _, bad := range []string{
		"https://loki:3100",
		"http://user:pw@loki:3100",
		"http://loki:3100/loki",
		"http://loki:3100?x=1",
		"http://example.com:3100",
		"http://10.0.0.5:3100",
		"http://loki:99999",
		"loki:3100",
		"http://",
		"http://loki:3100#frag",
		"http://LOKI:3100",
		"http://-loki:3100",
		"http://loki.monitoring:3100",
		"http://[::1]:3100",
	} {
		vars["LOKI_URL"] = bad
		_, err := Load(env(vars, files))
		if err == nil || !strings.Contains(err.Error(), "LOKI_URL") {
			t.Errorf("LOKI_URL %q should be refused, got %v", bad, err)
			continue
		}
		if strings.Contains(err.Error(), "pw@") {
			t.Errorf("the error echoes the value: %v", err)
		}
	}
	delete(vars, "LOKI_URL")
	vars["MONITORING_NETWORK"] = "bad net!"
	if _, err := Load(env(vars, files)); err == nil || !strings.Contains(err.Error(), "MONITORING_NETWORK") {
		t.Errorf("a bad network name should be refused, got %v", err)
	}
}
