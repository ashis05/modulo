package github

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestTokenRequests(t *testing.T) {
	if p := NewTokenRequest("r").Permissions; len(p) != 2 || p["deployments"] != "" {
		t.Errorf("build token must stay contents+statuses: %v", p)
	}
	if p := NewDeploymentsTokenRequest("r").Permissions; len(p) != 3 || p["deployments"] != "write" || p["statuses"] != "write" {
		t.Errorf("deployments token perms: %v", p)
	}
	if StatusContext("web") != "modulo/web" {
		t.Error("status context")
	}
}

func TestDeploymentCalls(t *testing.T) {
	var paths []string
	var bodies []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.Method+" "+r.URL.Path)
		var b map[string]any
		_ = json.NewDecoder(r.Body).Decode(&b)
		bodies = append(bodies, b)
		if strings.HasPrefix(r.URL.Path, "/repos/o/forbidden/") {
			w.WriteHeader(403)
			return
		}
		_, _ = w.Write([]byte(`{"id": 77}`))
	}))
	defer srv.Close()
	c := &Client{BaseURL: srv.URL, HTTP: srv.Client()}
	ctx := context.Background()
	tok := NewToken("ghs_secret")

	id, err := c.CreateDeployment(ctx, tok, "o/r", NewProductionDeployment("abc", "d"))
	if err != nil || id != 77 || paths[0] != "POST /repos/o/r/deployments" {
		t.Fatalf("id=%d err=%v paths=%v", id, err, paths)
	}
	b := bodies[0]
	if b["environment"] != "production" || b["auto_merge"] != false || b["transient_environment"] != false ||
		b["production_environment"] != true || len(b["required_contexts"].([]any)) != 0 {
		t.Errorf("deployment body %v", b)
	}
	err = c.CreateDeploymentStatus(ctx, tok, "o/r", 77, DeploymentStatus{State: "success", EnvironmentURL: "https://a.platform.test", LogURL: "https://p/x"})
	if err != nil || paths[1] != "POST /repos/o/r/deployments/77/statuses" ||
		bodies[1]["environment_url"] != "https://a.platform.test" || bodies[1]["log_url"] != "https://p/x" || bodies[1]["state"] != "success" {
		t.Errorf("status: %v %v %v", err, paths, bodies[1])
	}
	_, err = c.CreateDeployment(ctx, tok, "o/forbidden", NewProductionDeployment("abc", "d"))
	if !errors.Is(err, ErrForbidden) {
		t.Errorf("want ErrForbidden, got %v", err)
	}
	if err != nil && strings.Contains(err.Error(), "ghs_secret") {
		t.Error("token leaked into error")
	}
}
