package ghnotify

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/agent/internal/github"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
)

const secretToken = "ghs_verysecrettoken0123456789"

type fakeStore struct {
	mu  sync.Mutex
	row db.GetDeploymentWithAppRow
}

func (s *fakeStore) GetDeploymentWithApp(context.Context, uuid.UUID) (db.GetDeploymentWithAppRow, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.row, nil
}

func (s *fakeStore) SetDeploymentGithubID(_ context.Context, a db.SetDeploymentGithubIDParams) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.row.GithubDeploymentID = a.GithubDeploymentID
	return nil
}

type call struct {
	method, path string
	auth         string
	body         map[string]any
}

type fakeGitHub struct {
	mu            sync.Mutex
	calls         []call
	deployments   int // HTTP status for /deployments paths (0 = ok)
	tokenWithDeps int // HTTP status for the deployments token mint (0 = ok)
}

func (f *fakeGitHub) handler(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var b map[string]any
	_ = json.NewDecoder(r.Body).Decode(&b)
	f.calls = append(f.calls, call{r.Method, r.URL.Path, r.Header.Get("Authorization"), b})
	switch {
	case strings.HasSuffix(r.URL.Path, "/access_tokens"):
		perms, _ := b["permissions"].(map[string]any)
		if _, wantsDeps := perms["deployments"]; wantsDeps && f.tokenWithDeps != 0 {
			w.WriteHeader(f.tokenWithDeps)
			return
		}
		_, _ = w.Write([]byte(`{"token":"` + secretToken + `"}`))
	case strings.Contains(r.URL.Path, "/deployments"):
		if f.deployments != 0 {
			w.WriteHeader(f.deployments)
			return
		}
		_, _ = w.Write([]byte(`{"id": 4242}`))
	default:
		_, _ = w.Write([]byte(`{}`))
	}
}

func (f *fakeGitHub) paths() []string {
	var out []string
	for _, c := range f.calls {
		out = append(out, c.method+" "+c.path)
	}
	return out
}

func setup(t *testing.T, fg *fakeGitHub) (*Notifier, *fakeStore, *bytes.Buffer) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(fg.handler))
	t.Cleanup(srv.Close)
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	c := &github.Client{AppID: 1, Key: key, BaseURL: srv.URL, HTTP: srv.Client()}
	st := &fakeStore{row: db.GetDeploymentWithAppRow{
		DeploymentID: uuid.New(), AppSlug: "web", ProjectSlug: "proj", FullName: "acme/site",
		InstallationID: 9, CommitSha: pgtype.Text{String: strings.Repeat("a", 40), Valid: true},
	}}
	var buf bytes.Buffer
	n := &Notifier{Store: st, GH: c, PanelBaseURL: "https://panel.test", Log: slog.New(slog.NewTextHandler(&buf, nil))}
	return n, st, &buf
}

func TestLifecycle(t *testing.T) {
	fg := &fakeGitHub{}
	n, st, _ := setup(t, fg)
	ctx := context.Background()
	url := "https://web.platform.test"

	if err := n.Deploying(ctx, st.row, url); err != nil {
		t.Fatal(err)
	}
	if !st.row.GithubDeploymentID.Valid || st.row.GithubDeploymentID.Int64 != 4242 {
		t.Fatal("github deployment id not stored")
	}
	if err := n.Live(ctx, st.row, url); err != nil {
		t.Fatal(err)
	}
	old := st.row
	if err := n.Superseded(ctx, old, url); err != nil {
		t.Fatal(err)
	}

	// Find the calls that matter.
	var status, deployCreate, inProg, success, inactive *call
	for i := range fg.calls {
		c := &fg.calls[i]
		switch {
		case strings.Contains(c.path, "/statuses/") && c.body["state"] == "pending":
			status = c
		case c.path == "/repos/acme/site/deployments":
			deployCreate = c
		case strings.HasSuffix(c.path, "/deployments/4242/statuses") && c.body["state"] == "in_progress":
			inProg = c
		case strings.HasSuffix(c.path, "/deployments/4242/statuses") && c.body["state"] == "success":
			success = c
		case strings.HasSuffix(c.path, "/deployments/4242/statuses") && c.body["state"] == "inactive":
			inactive = c
		}
	}
	if status == nil || status.body["context"] != "modulo/web" || !strings.HasSuffix(status.path, "/statuses/"+strings.Repeat("a", 40)) {
		t.Errorf("pending status: %+v", status)
	}
	if deployCreate == nil || deployCreate.body["environment"] != "production" || deployCreate.body["production_environment"] != true {
		t.Errorf("deployment create: %+v", deployCreate)
	}
	if inProg == nil || success == nil || inactive == nil {
		t.Fatalf("missing statuses: %v", fg.paths())
	}
	if success.body["environment_url"] != url {
		t.Errorf("environment_url = %v", success.body["environment_url"])
	}
	if lu, _ := success.body["log_url"].(string); !strings.HasPrefix(lu, "https://panel.test/projects/proj/apps/web/deployments/") {
		t.Errorf("log_url = %v", success.body["log_url"])
	}
	// The deployments token must ask for deployments:write.
	perms, _ := fg.calls[0].body["permissions"].(map[string]any)
	if perms["deployments"] != "write" {
		t.Errorf("token perms %v", perms)
	}
	// Live success: commit status says "Live at".
	found := false
	for _, c := range fg.calls {
		if c.body["state"] == "success" && c.body["description"] == "Live at "+url && c.body["context"] == "modulo/web" {
			found = true
		}
	}
	if !found {
		t.Error("no success commit status with the live URL")
	}
}

func TestFailedKeepsDeployFailureOnly(t *testing.T) {
	fg := &fakeGitHub{}
	n, st, _ := setup(t, fg)
	// Never started on GitHub: failure posts the commit status only.
	if err := n.Failed(context.Background(), st.row, "u", "health check failed"); err != nil {
		t.Fatal(err)
	}
	for _, c := range fg.calls {
		if strings.Contains(c.path, "/deployments") {
			t.Errorf("unexpected deployments call %s", c.path)
		}
	}
	var got map[string]any
	for _, c := range fg.calls {
		if strings.Contains(c.path, "/statuses/") {
			got = c.body
		}
	}
	if got["state"] != "failure" || !strings.Contains(got["description"].(string), "health check failed") {
		t.Errorf("status body %v", got)
	}
}

func TestForbiddenIsLoggedOnceAndIgnored(t *testing.T) {
	fg := &fakeGitHub{deployments: 403}
	n, st, buf := setup(t, fg)
	ctx := context.Background()
	for _, f := range []func() error{
		func() error { return n.Deploying(ctx, st.row, "u") },
		func() error { return n.Live(ctx, st.row, "u") },
		func() error { return n.Failed(ctx, st.row, "u", "x") },
	} {
		if err := f(); err != nil {
			t.Fatalf("403 must not surface as an error: %v", err)
		}
	}
	if c := strings.Count(buf.String(), "Deployments: Read and write"); c != 1 {
		t.Errorf("help logged %d times, want once:\n%s", c, buf.String())
	}
	// Commit statuses still went out.
	if !strings.Contains(strings.Join(fg.paths(), "\n"), "/statuses/") {
		t.Error("commit status skipped")
	}
	if strings.Contains(buf.String(), secretToken) {
		t.Error("token leaked into the log")
	}
}

func TestMissingPermissionFallsBackToStatusOnly(t *testing.T) {
	fg := &fakeGitHub{tokenWithDeps: 422}
	n, st, buf := setup(t, fg)
	if err := n.Live(context.Background(), st.row, "https://web.platform.test"); err != nil {
		t.Fatal(err)
	}
	for _, c := range fg.calls {
		if strings.Contains(c.path, "/deployments") {
			t.Errorf("deployments call without permission: %s", c.path)
		}
	}
	if !strings.Contains(strings.Join(fg.paths(), "\n"), "/statuses/") {
		t.Error("commit status missing")
	}
	if !strings.Contains(buf.String(), "Deployments: Read and write") {
		t.Error("no help message logged")
	}
}

func TestTokenNeverLoggedOnFailingCall(t *testing.T) {
	fg := &fakeGitHub{deployments: 500}
	n, st, buf := setup(t, fg)
	err := n.Deploying(context.Background(), st.row, "u")
	if err == nil {
		t.Fatal("a 500 should be returned for the caller to log")
	}
	n.log().Warn("deploy notify failed", "err", err, "token", github.NewToken(secretToken))
	if strings.Contains(buf.String(), secretToken) || strings.Contains(err.Error(), secretToken) {
		t.Errorf("token leaked:\n%s\n%v", buf.String(), err)
	}
	if !strings.Contains(buf.String(), "[redacted]") {
		t.Error("expected the redaction marker")
	}
}
