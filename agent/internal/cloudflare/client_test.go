package cloudflare

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ashis05/modulo/agent/internal/config"
)

const testToken = "tok-SUPER-secret-12345"

func newTest(t *testing.T, h http.HandlerFunc) *Client {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return New(config.NewSecret(testToken), Options{
		BaseURL: srv.URL, FallbackOrigin: "edge.example.com",
		Sleep: func(context.Context, time.Duration) {},
	})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func ok(result any) map[string]any {
	return map[string]any{"success": true, "errors": []any{}, "result": result}
}

func TestEnvelopeAndAuthHeader(t *testing.T) {
	c := newTest(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+testToken {
			t.Errorf("auth header = %q", r.Header.Get("Authorization"))
		}
		writeJSON(w, 200, ok([]Zone{{ID: "z1", Name: "example.com"}}))
	})
	zs, err := c.ListZones(context.Background())
	if err != nil || len(zs) != 1 || zs[0].Name != "example.com" {
		t.Fatalf("zones = %v, %v", zs, err)
	}
}

func TestCreateHostnameBodyAndRecords(t *testing.T) {
	c := newTest(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/zones/zone1/custom_hostnames" {
			t.Errorf("%s %s", r.Method, r.URL.Path)
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		ssl := body["ssl"].(map[string]any)
		if body["hostname"] != "shop.acme.com" || ssl["method"] != "txt" || ssl["type"] != "dv" ||
			ssl["settings"].(map[string]any)["min_tls_version"] != "1.2" {
			t.Errorf("body = %v", body)
		}
		writeJSON(w, 200, ok(map[string]any{
			"id": "h1", "hostname": "shop.acme.com", "status": "pending",
			"verification_errors":    []string{"not yet"},
			"ownership_verification": map[string]any{"type": "txt", "name": "_cf-custom-hostname.shop.acme.com", "value": "own-1"},
			"ssl": map[string]any{
				"status":            "pending_validation",
				"validation_errors": []map[string]string{{"message": "dcv pending"}},
				"validation_records": []map[string]string{
					{"txt_name": "_acme-challenge.shop.acme.com", "txt_value": "dcv-1"},
					{"cname": "x.shop.acme.com", "cname_target": "y.dcv.cloudflare.com"},
					{"emails": "ignored"},
				},
			},
		}))
	})
	h, err := c.CreateCustomHostname(context.Background(), "zone1", CreateHostnameInput{Hostname: "shop.acme.com"})
	if err != nil {
		t.Fatal(err)
	}
	if h.ID != "h1" || h.Status != "pending" || h.SSLStatus != "pending_validation" {
		t.Fatalf("h = %+v", h)
	}
	want := []DNSRecord{
		{"CNAME", "shop.acme.com", "edge.example.com"},
		{"TXT", "_cf-custom-hostname.shop.acme.com", "own-1"},
		{"TXT", "_acme-challenge.shop.acme.com", "dcv-1"},
		{"CNAME", "x.shop.acme.com", "y.dcv.cloudflare.com"},
	}
	if fmt.Sprint(h.Records) != fmt.Sprint(want) {
		t.Fatalf("records = %v", h.Records)
	}
	if len(h.Errors) != 2 {
		t.Fatalf("errors = %v", h.Errors)
	}
}

func TestTolerantHostnameShape(t *testing.T) {
	c := newTest(t, func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, ok(map[string]any{"id": "h1", "hostname": "a.b.com", "status": "active", "verification_errors": nil, "ssl": map[string]any{"status": "active"}}))
	})
	h, err := c.GetCustomHostname(context.Background(), "z", "h1")
	if err != nil || h.Status != "active" || h.SSLStatus != SSLActive || len(h.Errors) != 0 {
		t.Fatalf("%+v %v", h, err)
	}
}

func TestDeleteNotFoundIsSuccess(t *testing.T) {
	c := newTest(t, func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 404, map[string]any{"success": false, "errors": []CFError{{Code: 1551, Message: "not found"}}})
	})
	if err := c.DeleteCustomHostname(context.Background(), "z", "h"); err != nil {
		t.Fatalf("delete 404 = %v", err)
	}
	if _, err := c.GetCustomHostname(context.Background(), "z", "h"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("get 404 = %v", err)
	}
}

func TestCountAndListPaging(t *testing.T) {
	c := newTest(t, func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if q.Get("per_page") == "5" {
			writeJSON(w, 200, map[string]any{"success": true, "result": []any{}, "result_info": map[string]any{"total_count": 37}})
			return
		}
		page := q.Get("page")
		res := []map[string]string{{"id": "a" + page, "hostname": "h" + page + ".com"}}
		writeJSON(w, 200, map[string]any{"success": true, "result": res, "result_info": map[string]any{"total_pages": 2}})
	})
	n, err := c.CountCustomHostnames(context.Background(), "z")
	if err != nil || n != 37 {
		t.Fatalf("count = %d %v", n, err)
	}
	l, err := c.ListCustomHostnames(context.Background(), "z")
	if err != nil || len(l) != 2 || l[1].ID != "a2" {
		t.Fatalf("list = %v %v", l, err)
	}
}

func TestRetryGetOn429And5xx(t *testing.T) {
	var n atomic.Int32
	c := newTest(t, func(w http.ResponseWriter, r *http.Request) {
		switch n.Add(1) {
		case 1:
			w.Header().Set("Retry-After", "1")
			writeJSON(w, 429, map[string]any{"success": false, "errors": []CFError{{Code: 971, Message: "slow down"}}})
		case 2:
			writeJSON(w, 502, map[string]any{"success": false})
		default:
			writeJSON(w, 200, ok([]Zone{}))
		}
	})
	if _, err := c.ListZones(context.Background()); err != nil {
		t.Fatalf("expected success after retries: %v", err)
	}
	if n.Load() != 3 {
		t.Fatalf("calls = %d", n.Load())
	}
}

func TestGetGivesUpAfterBoundedRetries(t *testing.T) {
	var n atomic.Int32
	c := newTest(t, func(w http.ResponseWriter, r *http.Request) {
		n.Add(1)
		writeJSON(w, 429, map[string]any{"success": false, "errors": []CFError{{Code: 971, Message: "slow"}}})
	})
	_, err := c.ListZones(context.Background())
	if !errors.Is(err, ErrRateLimited) || n.Load() != maxAttempts {
		t.Fatalf("err = %v calls = %d", err, n.Load())
	}
}

func TestNoRetryForWrites(t *testing.T) {
	for _, call := range []func(*Client) error{
		func(c *Client) error {
			_, err := c.CreateCustomHostname(context.Background(), "z", CreateHostnameInput{Hostname: "a.b.com"})
			return err
		},
		func(c *Client) error {
			return c.PutTunnelConfig(context.Background(), "a", "t", TunnelConfig{})
		},
		func(c *Client) error { return c.DeleteCustomHostname(context.Background(), "z", "h") },
	} {
		var n atomic.Int32
		c := newTest(t, func(w http.ResponseWriter, r *http.Request) {
			n.Add(1)
			writeJSON(w, 503, map[string]any{"success": false})
		})
		if err := call(c); err == nil {
			t.Fatal("want error")
		}
		if n.Load() != 1 {
			t.Fatalf("write retried: %d calls", n.Load())
		}
	}
}

func TestErrorCarriesCodeMethodAndRoute(t *testing.T) {
	c := newTest(t, func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 400, map[string]any{"success": false, "errors": []CFError{{Code: 1406, Message: "Duplicate custom hostname found."}}})
	})
	_, err := c.CreateCustomHostname(context.Background(), "z", CreateHostnameInput{Hostname: "a.b.com"})
	if !errors.Is(err, ErrConflict) {
		t.Fatalf("want ErrConflict: %v", err)
	}
	for _, s := range []string{"POST", "/zones/{id}/custom_hostnames", "1406", "Duplicate"} {
		if !strings.Contains(err.Error(), s) {
			t.Errorf("error %q lacks %q", err, s)
		}
	}
}

func TestUnauthorized(t *testing.T) {
	c := newTest(t, func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 403, map[string]any{"success": false, "errors": []CFError{{Code: 10000, Message: "Authentication error"}}})
	})
	if _, err := c.ListZones(context.Background()); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("err = %v", err)
	}
}

func TestTimeout(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	defer srv.Close()
	c := New(config.NewSecret(testToken), Options{BaseURL: srv.URL, HTTPClient: &http.Client{Timeout: 50 * time.Millisecond}, Sleep: func(context.Context, time.Duration) {}})
	if _, err := c.ListZones(context.Background()); err == nil {
		t.Fatal("want timeout error")
	}
}

// Nothing secret in errors or logs, whatever fails.
func TestRedaction(t *testing.T) {
	const zone = "zoneSECRETid0123456789abcdef0123"
	const acct = "acctSECRETid0123456789abcdef0123"
	servers := map[string]http.HandlerFunc{
		// Cloudflare echoes the token in its error message.
		"echo": func(w http.ResponseWriter, r *http.Request) {
			writeJSON(w, 400, map[string]any{"success": false, "errors": []CFError{{Code: 6003, Message: "bad header: " + r.Header.Get("Authorization")}}})
		},
		"500": func(w http.ResponseWriter, r *http.Request) { writeJSON(w, 500, map[string]any{"success": false}) },
		"garbage": func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.WriteString(w, "not json "+testToken)
		},
		"drop": func(w http.ResponseWriter, r *http.Request) {
			hj := w.(http.Hijacker)
			conn, _, _ := hj.Hijack()
			_ = conn.Close()
		},
	}
	for name, h := range servers {
		t.Run(name, func(t *testing.T) {
			var logs bytes.Buffer
			log := slog.New(slog.NewTextHandler(&logs, nil))
			c := newTest(t, h)
			calls := map[string]func() error{
				"count": func() error { _, e := c.CountCustomHostnames(context.Background(), zone); return e },
				"create": func() error {
					_, e := c.CreateCustomHostname(context.Background(), zone, CreateHostnameInput{Hostname: "a.b.com"})
					return e
				},
				"put": func() error { return c.PutTunnelConfig(context.Background(), acct, zone, TunnelConfig{}) },
				"get": func() error { _, e := c.GetTunnelConfig(context.Background(), acct, zone); return e },
			}
			for cn, call := range calls {
				err := call()
				if err == nil {
					t.Fatalf("%s: want error", cn)
				}
				log.Error("call failed", "err", err, "token", config.NewSecret(testToken))
				texts := []string{err.Error(), fmt.Sprintf("%+v", err), fmt.Sprintf("%v", err), fmt.Sprintf("%#v", err)}
				for _, txt := range texts {
					for _, bad := range []string{testToken, "Bearer", zone, acct} {
						if strings.Contains(txt, bad) {
							t.Errorf("%s/%s: %q leaks %q", name, cn, txt, bad)
						}
					}
				}
			}
			for _, bad := range []string{testToken, "Bearer", zone, acct} {
				if strings.Contains(logs.String(), bad) {
					t.Errorf("%s: log leaks %q: %s", name, bad, logs.String())
				}
			}
		})
	}
}

func TestTunnelTokenIsSecret(t *testing.T) {
	c := newTest(t, func(w http.ResponseWriter, r *http.Request) { writeJSON(w, 200, ok("the-connector-token")) })
	s, err := c.TunnelToken(context.Background(), "a", "t")
	if err != nil || s.Value() != "the-connector-token" || strings.Contains(fmt.Sprint(s), "connector") {
		t.Fatalf("%v %v", s, err)
	}
}

func TestRenameTunnelPatchesOnlyTheName(t *testing.T) {
	var method, path, body string
	c := newTest(t, func(w http.ResponseWriter, r *http.Request) {
		method, path = r.Method, r.URL.Path
		b, _ := io.ReadAll(r.Body)
		body = string(b)
		writeJSON(w, 200, ok(map[string]any{"id": "t1", "name": "modulo-shop"}))
	})
	if err := c.RenameTunnel(context.Background(), "acc1", "t1", "modulo-shop"); err != nil {
		t.Fatal(err)
	}
	if method != http.MethodPatch || path != "/accounts/acc1/cfd_tunnel/t1" || body != `{"name":"modulo-shop"}` {
		t.Fatalf("%s %s %s", method, path, body)
	}
}

func TestRenameTunnelMapsErrors(t *testing.T) {
	for status, want := range map[int]error{403: ErrUnauthorized, 404: ErrNotFound} {
		c := newTest(t, func(w http.ResponseWriter, r *http.Request) {
			writeJSON(w, status, map[string]any{"success": false, "errors": []any{map[string]any{"code": 1000, "message": "no"}}})
		})
		if err := c.RenameTunnel(context.Background(), "a", "t", "n"); !errors.Is(err, want) {
			t.Errorf("status %d: %v, want %v", status, err, want)
		}
	}
}

func TestFindZoneTriesParents(t *testing.T) {
	var asked []string
	c := newTest(t, func(w http.ResponseWriter, r *http.Request) {
		n := r.URL.Query().Get("name")
		asked = append(asked, n)
		if n == "acme.com" {
			writeJSON(w, 200, ok([]Zone{{ID: "z9", Name: "acme.com"}}))
			return
		}
		writeJSON(w, 200, ok([]Zone{}))
	})
	z, err := c.FindZone(context.Background(), "*.shop.acme.com")
	if err != nil || z.ID != "z9" || fmt.Sprint(asked) != "[shop.acme.com acme.com]" {
		t.Fatalf("%v %v %v", z, err, asked)
	}
	if _, err := c.FindZone(context.Background(), "x.nowhere.org"); !errors.Is(err, ErrZoneNotFound) {
		t.Fatalf("err = %v", err)
	}
}

func TestMode2Lookups(t *testing.T) {
	c := newTest(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/user/tokens/verify":
			writeJSON(w, 403, map[string]any{"success": false, "errors": []any{map[string]any{"code": 1000, "message": "not a user token"}}})
		case "/accounts/acc1/tokens/verify":
			writeJSON(w, 200, ok(map[string]any{"status": "active"}))
		case "/accounts/acc1/cfd_tunnel":
			if r.URL.Query().Get("name") != "modulo-p" || r.URL.Query().Get("is_deleted") != "false" {
				t.Errorf("query = %v", r.URL.Query())
			}
			writeJSON(w, 200, ok([]map[string]any{{"id": "t1", "name": "modulo-p"}}))
		case "/accounts/acc1/cfd_tunnel/t1":
			writeJSON(w, 200, ok(map[string]any{"status": "healthy"}))
		case "/zones/z1/dns_records":
			writeJSON(w, 200, ok([]map[string]any{{"id": "r1", "type": "A", "name": "*.example.com", "content": "1.2.3.4"}}))
		default:
			t.Errorf("unexpected %s", r.URL.Path)
		}
	})
	ctx := context.Background()
	if err := c.VerifyToken(ctx, "acc1"); err != nil {
		t.Fatalf("verify: %v", err)
	}
	if tn, found, err := c.FindTunnelByName(ctx, "acc1", "modulo-p"); err != nil || !found || tn.ID != "t1" {
		t.Fatalf("find tunnel: %v %v %v", tn, found, err)
	}
	if up, err := c.TunnelConnected(ctx, "acc1", "t1"); err != nil || !up {
		t.Fatalf("connected: %v %v", up, err)
	}
	rs, err := c.ListDNSRecords(ctx, "z1", "*.example.com")
	if err != nil || len(rs) != 1 || rs[0].Type != "A" {
		t.Fatalf("records: %v %v", rs, err)
	}
}

func TestVerifyTokenRejectsBothKinds(t *testing.T) {
	c := newTest(t, func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 401, map[string]any{"success": false, "errors": []any{map[string]any{"code": 1000, "message": "bad"}}})
	})
	if err := c.VerifyToken(context.Background(), "acc1"); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("err = %v", err)
	}
}

func TestDuplicateRecordIsAConflict(t *testing.T) {
	c := newTest(t, func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 400, map[string]any{"success": false, "errors": []any{map[string]any{"code": 81058, "message": "record exists"}}})
	})
	_, err := c.CreateDNSRecord(context.Background(), "z1", DNSRecordInput{Name: "x.example.com", Content: "t.cfargotunnel.com"})
	if !errors.Is(err, ErrConflict) {
		t.Fatalf("err = %v", err)
	}
}
