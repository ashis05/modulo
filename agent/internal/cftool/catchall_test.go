package cftool

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ashis05/modulo/agent/internal/cloudflare"
	"github.com/ashis05/modulo/agent/internal/config"
)

const (
	acct   = "0123456789abcdef0123456789abcdef"
	tunnel = "11111111-2222-3333-4444-555555555555"
	token  = "tun-edit-TOKEN-xyz"
)

// A realistic multi-host ingress, with keys Modulo does not model at every level.
const liveConfig = `{
  "ingress": [
    {"hostname": "api.platform.test", "path": "^/v1", "service": "http://api:80"},
    {"hostname": "app-one.platform.test", "service": "http://app-one:3000", "originRequest": {"noTLSVerify": true}},
    {"hostname": "app-two.platform.test", "service": "http://app-two:80"},
    {"hostname": "docs.platform.test", "service": "http://docs:80", "futureRuleKey": {"a": [1, 2]}},
    {"hostname": "modulo.platform.test", "service": "http://traefik:80"},
    {"hostname": "edge.platform.test", "service": "http://traefik:80"},
    {"hostname": "*.platform.test", "service": "http://traefik:80"},
    {"service": "http_status:404", "originRequest": {"connectTimeout": 5}, "catchAllExtra": true}
  ],
  "originRequest": {"http2Origin": true},
  "warp-routing": {"enabled": true},
  "someFutureTopLevel": {"x": 1}
}`

// cfServer is a stateful stand-in for the tunnel configuration endpoint.
type cfServer struct {
	mu   sync.Mutex
	cfg  string // the "config" object
	ver  int
	gets int
	puts []string // PUT bodies' config objects
	// hooks
	onGet   func(n int, cfg string) string // may return different config text for GET number n (1-based)
	onPut   func(cfg string) string        // what actually gets stored
	failPut bool
}

func (s *cfServer) handler(t *testing.T) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		if r.Header.Get("Authorization") != "Bearer "+token {
			http.Error(w, "no", 401)
			return
		}
		switch r.Method {
		case http.MethodGet:
			s.gets++
			cfg := s.cfg
			if s.onGet != nil {
				cfg = s.onGet(s.gets, cfg)
			}
			_, _ = io.WriteString(w, `{"success":true,"errors":[],"result":{"tunnel_id":"x","version":`+itoa(s.ver)+`,"config":`+cfg+`}}`)
		case http.MethodPut:
			if s.failPut {
				w.WriteHeader(500)
				_, _ = io.WriteString(w, `{"success":false,"errors":[{"code":1,"message":"boom"}]}`)
				return
			}
			var body struct {
				Config json.RawMessage `json:"config"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			s.puts = append(s.puts, string(body.Config))
			stored := string(body.Config)
			if s.onPut != nil {
				stored = s.onPut(stored)
			}
			s.cfg = stored
			s.ver++
			_, _ = io.WriteString(w, `{"success":true,"errors":[],"result":{}}`)
		}
	}
}

func itoa(n int) string { b, _ := json.Marshal(n); return string(b) }

func setup(t *testing.T, cfg string) (*cfServer, cloudflare.API, options) {
	t.Helper()
	s := &cfServer{cfg: cfg, ver: 7}
	srv := httptest.NewServer(s.handler(t))
	t.Cleanup(srv.Close)
	api := cloudflare.New(config.NewSecret(token), cloudflare.Options{BaseURL: srv.URL, Sleep: func(context.Context, time.Duration) {}})
	return s, api, options{
		AccountID: acct, TunnelID: tunnel, Domain: "platform.test", BackupDir: t.TempDir(),
		Now: func() time.Time { return time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC) },
	}
}

func runIt(t *testing.T, api cloudflare.API, o options) (int, string, string) {
	t.Helper()
	var out, errb bytes.Buffer
	code := run(context.Background(), api, o, &out, &errb)
	if strings.Contains(out.String()+errb.String(), token) {
		t.Fatal("output contains the token")
	}
	return code, out.String(), errb.String()
}

func canonJSON(t *testing.T, s string) any {
	t.Helper()
	var v any
	if err := json.Unmarshal([]byte(s), &v); err != nil {
		t.Fatalf("bad json %q: %v", s, err)
	}
	return v
}

func TestDryRunChangesNothing(t *testing.T) {
	s, api, o := setup(t, liveConfig)
	code, out, errs := runIt(t, api, o)
	if code != 0 {
		t.Fatalf("code %d: %s", code, errs)
	}
	if len(s.puts) != 0 {
		t.Fatal("dry run made a PUT")
	}
	if entries, _ := os.ReadDir(o.BackupDir); len(entries) != 0 {
		t.Fatal("dry run wrote a backup")
	}
	if !strings.Contains(out, "DRY RUN") || !strings.Contains(out, "(catch-all)") {
		t.Fatalf("out = %s", out)
	}
	// exactly one removed and one added line: the service
	var minus, plus []string
	for _, l := range strings.Split(out, "\n") {
		if strings.HasPrefix(l, "- ") {
			minus = append(minus, l)
		}
		if strings.HasPrefix(l, "+ ") {
			plus = append(plus, l)
		}
	}
	if len(minus) != 1 || len(plus) != 1 || !strings.Contains(minus[0], "http_status:404") || !strings.Contains(plus[0], "http://traefik:80") {
		t.Fatalf("diff = %v / %v\n%s", minus, plus, out)
	}
	if strings.Contains(out, "noTLSVerify\": true") && strings.Contains(strings.Split(out, "Diff")[0], "true") {
		t.Fatal("rule listing printed origin request values")
	}
}

func TestApplyChangesOnlyTheFinalService(t *testing.T) {
	s, api, o := setup(t, liveConfig)
	o.Apply = true
	code, out, errs := runIt(t, api, o)
	if code != 0 {
		t.Fatalf("code %d: %s %s", code, out, errs)
	}
	if len(s.puts) != 1 {
		t.Fatalf("puts = %d", len(s.puts))
	}
	want := canonJSON(t, liveConfig).(map[string]any)
	ing := want["ingress"].([]any)
	ing[len(ing)-1].(map[string]any)["service"] = "http://traefik:80"
	if !reflect.DeepEqual(canonJSON(t, s.puts[0]), want) {
		t.Fatalf("PUT body differs from the original in more than the final service:\n%s", s.puts[0])
	}
	if !reflect.DeepEqual(canonJSON(t, s.cfg), want) {
		t.Fatal("stored config differs")
	}
	// backup exists, holds the original, and the restore line names it
	matches, _ := filepath.Glob(filepath.Join(o.BackupDir, "catchall-backup-*.json"))
	if len(matches) != 1 || !strings.Contains(out, matches[0]) || !strings.Contains(out, "--restore") {
		t.Fatalf("backup = %v out = %s", matches, out)
	}
	if fi, _ := os.Stat(matches[0]); fi.Mode().Perm() != 0o600 {
		t.Fatalf("backup mode %v", fi.Mode())
	}
	b, err := readBackup(matches[0])
	if err != nil || b.TunnelID != tunnel {
		t.Fatalf("backup: %+v %v", b, err)
	}
	var raw struct{ Config json.RawMessage }
	data, _ := os.ReadFile(matches[0])
	_ = json.Unmarshal(data, &raw)
	if !reflect.DeepEqual(canonJSON(t, string(raw.Config)), canonJSON(t, liveConfig)) {
		t.Fatal("backup is not the original config")
	}
}

func TestApplyThenAlreadyDone(t *testing.T) {
	s, api, o := setup(t, liveConfig)
	o.Apply = true
	if code, _, e := runIt(t, api, o); code != 0 {
		t.Fatal(e)
	}
	o.Now = func() time.Time { return time.Date(2026, 12, 7, 10, 0, 5, 0, time.UTC) }
	code, out, _ := runIt(t, api, o)
	if code != 0 || !strings.Contains(out, "Already done") || len(s.puts) != 1 {
		t.Fatalf("code %d puts %d out %s", code, len(s.puts), out)
	}
}

func TestBackupFailureStopsBeforeAnyWrite(t *testing.T) {
	s, api, o := setup(t, liveConfig)
	file := filepath.Join(t.TempDir(), "afile")
	_ = os.WriteFile(file, []byte("x"), 0o600)
	o.BackupDir = filepath.Join(file, "sub") // a directory under a regular file: cannot be created
	o.Apply = true
	code, _, errs := runIt(t, api, o)
	if code == 0 || !strings.Contains(errs, "backup") || len(s.puts) != 0 {
		t.Fatalf("code %d puts %d err %s", code, len(s.puts), errs)
	}
}

func TestRefuseUnexpectedShapes(t *testing.T) {
	mut := func(f func(ing []any) []any) string {
		var c map[string]any
		_ = json.Unmarshal([]byte(liveConfig), &c)
		c["ingress"] = f(c["ingress"].([]any))
		b, _ := json.Marshal(c)
		return string(b)
	}
	cases := map[string]string{
		"no catch-all":       mut(func(i []any) []any { return i[:len(i)-1] }),
		"catch-all not last": mut(func(i []any) []any { return append([]any{i[len(i)-1]}, i[:len(i)-1]...) }),
		"hostless in middle": mut(func(i []any) []any {
			x := append([]any{}, i...)
			x[2] = map[string]any{"service": "http_status:404"}
			return x
		}),
		"no wildcard": mut(func(i []any) []any { return append(append([]any{}, i[:6]...), i[7]) }),
		"no Modulo":   mut(func(i []any) []any { return append(append([]any{}, i[:4]...), i[5:]...) }),
		"edge below wildcard": mut(func(i []any) []any {
			return append(append([]any{}, i[:5]...), i[6], i[5], i[7])
		}),
		"odd final service": mut(func(i []any) []any {
			i[len(i)-1].(map[string]any)["service"] = "http_status:503"
			return i
		}),
		"empty": `{"ingress": []}`,
	}
	for name, cfg := range cases {
		t.Run(name, func(t *testing.T) {
			s, api, o := setup(t, cfg)
			o.Apply = true
			code, _, errs := runIt(t, api, o)
			if code == 0 || !strings.Contains(errs, "refusing") || len(s.puts) != 0 {
				t.Fatalf("code %d puts %d err %q", code, len(s.puts), errs)
			}
		})
	}
}

func TestAbortsWhenConfigChangedAfterDiff(t *testing.T) {
	s, api, o := setup(t, liveConfig)
	o.Apply = true
	s.onGet = func(n int, cfg string) string {
		if n >= 2 { // someone edited the tunnel after the diff was made
			return strings.Replace(cfg, "http://app-one:3000", "http://app-one:9999", 1)
		}
		return cfg
	}
	code, _, errs := runIt(t, api, o)
	if code == 0 || !strings.Contains(errs, "changed after the diff") || len(s.puts) != 0 {
		t.Fatalf("code %d puts %d err %q", code, len(s.puts), errs)
	}
}

func TestRollbackWhenVerificationFails(t *testing.T) {
	s, api, o := setup(t, liveConfig)
	o.Apply = true
	first := true
	// Cloudflare "drops" a key on the first write only; the rollback write is stored as is.
	s.onPut = func(cfg string) string {
		if first {
			first = false
			return strings.Replace(cfg, `,"warp-routing":{"enabled":true}`, "", 1)
		}
		return cfg
	}
	code, out, errs := runIt(t, api, o)
	if code == 0 || !strings.Contains(errs, "verification failed") || !strings.Contains(out, "Rolled back") {
		t.Fatalf("code %d out %s err %s", code, out, errs)
	}
	if len(s.puts) != 2 {
		t.Fatalf("puts = %d", len(s.puts))
	}
	if !reflect.DeepEqual(canonJSON(t, s.puts[1]), canonJSON(t, liveConfig)) {
		t.Fatal("the rollback did not put the original back")
	}
	if !reflect.DeepEqual(canonJSON(t, s.cfg), canonJSON(t, liveConfig)) {
		t.Fatal("live config is not the original after rollback")
	}
}

func TestFailedPutLeavesOriginal(t *testing.T) {
	s, api, o := setup(t, liveConfig)
	o.Apply = true
	s.failPut = true
	code, out, errs := runIt(t, api, o)
	if code == 0 || !strings.Contains(errs, "update failed") || !strings.Contains(out, "unchanged") {
		t.Fatalf("code %d out %s err %s", code, out, errs)
	}
}

func TestRestore(t *testing.T) {
	s, api, o := setup(t, liveConfig)
	o.Apply = true
	if code, _, e := runIt(t, api, o); code != 0 {
		t.Fatal(e)
	}
	backups, _ := filepath.Glob(filepath.Join(o.BackupDir, "catchall-backup-*.json"))

	// dry run of the restore changes nothing
	r := o
	r.Apply = false
	r.Restore = backups[0]
	r.Now = func() time.Time { return time.Date(2026, 12, 7, 11, 0, 0, 0, time.UTC) }
	code, out, errs := runIt(t, api, r)
	if code != 0 || len(s.puts) != 1 || !strings.Contains(out, "DRY RUN") || !strings.Contains(out, "+ ") {
		t.Fatalf("code %d puts %d out %s err %s", code, len(s.puts), out, errs)
	}
	// apply restores the original, key for key
	r.Apply = true
	code, out, errs = runIt(t, api, r)
	if code != 0 {
		t.Fatalf("code %d out %s err %s", code, out, errs)
	}
	if !reflect.DeepEqual(canonJSON(t, s.cfg), canonJSON(t, liveConfig)) {
		t.Fatalf("restore did not bring back the original:\n%s", s.cfg)
	}
}

func TestRestoreRefusesWrongTunnelAndBadFile(t *testing.T) {
	s, api, o := setup(t, liveConfig)
	o.Apply = true
	bad := filepath.Join(t.TempDir(), "b.json")
	_ = os.WriteFile(bad, []byte(`{"account_id":"`+acct+`","tunnel_id":"other","config":{"ingress":[{"service":"http_status:404"}]}}`), 0o600)
	o.Restore = bad
	if code, _, errs := runIt(t, api, o); code == 0 || !strings.Contains(errs, "different tunnel") || len(s.puts) != 0 {
		t.Fatalf("code %d err %s", code, errs)
	}
	_ = os.WriteFile(bad, []byte(`not json`), 0o600)
	if code, _, _ := runIt(t, api, o); code == 0 || len(s.puts) != 0 {
		t.Fatal("restore of a bad file went ahead")
	}
}

func TestDryRunWithFakeAPI(t *testing.T) {
	f := &cloudflare.Fake{Configs: map[string]cloudflare.TunnelConfig{}}
	var cfg cloudflare.TunnelConfig
	if err := json.Unmarshal([]byte(liveConfig), &cfg); err != nil {
		t.Fatal(err)
	}
	f.Configs[tunnel] = cfg
	var out, errb bytes.Buffer
	code := run(context.Background(), f, options{AccountID: acct, TunnelID: tunnel, Domain: "platform.test", Now: time.Now}, &out, &errb)
	if code != 0 || len(f.CallsTo("PutTunnelConfig")) != 0 {
		t.Fatalf("code %d calls %v", code, f.Calls)
	}
}

func TestApiErrorOnRead(t *testing.T) {
	f := &cloudflare.Fake{Fail: map[string]error{"GetTunnelConfig": errors.New("down")}}
	var out, errb bytes.Buffer
	if code := run(context.Background(), f, options{Now: time.Now}, &out, &errb); code == 0 {
		t.Fatal("want failure")
	}
}

func TestMainChecksEnvironmentAndNeverPrintsToken(t *testing.T) {
	env := map[string]string{"APP_DOMAIN": "platform.test", "CF_ACCOUNT_ID": acct, "CF_TUNNEL_ID": tunnel, "CF_TUNNEL_TOKEN_FILE": "/run/secrets/cf-tunnel-token"}
	getenv := func(k string) string { return env[k] }
	var out, errb bytes.Buffer
	missing := func(string) ([]byte, error) { return nil, os.ErrNotExist }
	if code := mainWith([]string{"tunnel-catchall"}, getenv, missing, &out, &errb); code != 2 || !strings.Contains(errb.String(), "no tunnel token") {
		t.Fatalf("code %d err %s", code, errb.String())
	}
	if code := mainWith([]string{"bogus"}, getenv, missing, &out, &errb); code != 2 {
		t.Fatalf("code %d", code)
	}
	env["CF_TUNNEL_ID"] = "nope"
	if code := mainWith([]string{"tunnel-catchall"}, getenv, missing, &out, &errb); code != 2 {
		t.Fatalf("code %d", code)
	}
}
