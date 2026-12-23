package cloudflare

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"reflect"
	"testing"
)

// A realistic config with keys Modulo does not model, at every level.
const realisticConfig = `{
  "tunnel_id": "t-1",
  "version": 41,
  "config": {
    "ingress": [
      {"hostname": "app-one.platform.test", "service": "http://app-one:3000", "originRequest": {"noTLSVerify": true, "connectTimeout": 30}},
      {"hostname": "api.platform.test", "path": "^/api", "service": "http://api:80", "futureRuleKey": {"a": [1, 2]}},
      {"hostname": "*.platform.test", "service": "http://traefik:80"},
      {"service": "http_status:404"}
    ],
    "originRequest": {"http2Origin": true, "access": {"required": false}},
    "warp-routing": {"enabled": true},
    "someFutureTopLevel": {"x": 1}
  }
}`

func canon(t *testing.T, b []byte) any {
	t.Helper()
	var v any
	if err := json.Unmarshal(b, &v); err != nil {
		t.Fatal(err)
	}
	return v
}

func TestTunnelConfigRoundTripKeepsEverything(t *testing.T) {
	var gotPut []byte
	c := newTest(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut {
			gotPut, _ = io.ReadAll(r.Body)
			writeJSON(w, 200, ok(map[string]any{}))
			return
		}
		_, _ = io.WriteString(w, `{"success":true,"errors":[],"result":`+realisticConfig+`}`)
	})
	cfg, err := c.GetTunnelConfig(context.Background(), "acct", "t-1")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Version != 41 || len(cfg.Ingress) != 4 || cfg.Extra["someFutureTopLevel"] == nil || cfg.Ingress[1].Extra["futureRuleKey"] == nil {
		t.Fatalf("cfg = %+v", cfg)
	}
	if err := c.PutTunnelConfig(context.Background(), "acct", "t-1", cfg); err != nil {
		t.Fatal(err)
	}
	var want struct {
		Config json.RawMessage `json:"config"`
	}
	_ = json.Unmarshal([]byte(realisticConfig), &want)
	var sent struct {
		Config json.RawMessage `json:"config"`
	}
	if err := json.Unmarshal(gotPut, &sent); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(canon(t, sent.Config), canon(t, want.Config)) {
		t.Fatalf("PUT body differs from GET config:\n got %s\nwant %s", sent.Config, want.Config)
	}
}

func TestIngressRuleRejectsNonStringService(t *testing.T) {
	var r IngressRule
	if err := json.Unmarshal([]byte(`{"service": 5}`), &r); err == nil {
		t.Fatal("want error")
	}
}
