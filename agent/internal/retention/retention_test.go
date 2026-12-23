package retention

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ashis05/modulo/agent/internal/config"
	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/agent/internal/dockerx"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
)

// fakeRegistry serves the bits of the v2 API retention uses.
type fakeRegistry struct {
	mu      sync.Mutex
	tags    map[string]string // "repo:tag" to digest
	deleted []string          // digests
	auth    string
	downFor int // /v2/ answers 503 this many times first
	srv     *httptest.Server
}

func newFakeRegistry(t *testing.T) *fakeRegistry {
	f := &fakeRegistry{tags: map[string]string{}}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeRegistry) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	u, p, _ := r.BasicAuth()
	if u != "agent" || p != "pw" {
		w.WriteHeader(401)
		return
	}
	if r.URL.Path == "/v2/" {
		if f.downFor > 0 {
			f.downFor--
			w.WriteHeader(503)
			return
		}
		w.WriteHeader(200)
		return
	}
	// /v2/<repo>/manifests/<ref>
	rest := strings.TrimPrefix(r.URL.Path, "/v2/")
	i := strings.LastIndex(rest, "/manifests/")
	repo, ref := rest[:i], rest[i+len("/manifests/"):]
	switch r.Method {
	case http.MethodGet:
		d, ok := f.tags[repo+":"+ref]
		if !ok {
			w.WriteHeader(404)
			return
		}
		w.Header().Set("Docker-Content-Digest", d)
		_, _ = w.Write([]byte(`{"config":{"size":100},"layers":[{"size":1000},{"size":2000}]}`))
	case http.MethodDelete:
		f.deleted = append(f.deleted, ref)
		for k, d := range f.tags {
			if d == ref && strings.HasPrefix(k, repo+":") {
				delete(f.tags, k)
			}
		}
		w.WriteHeader(202)
	}
}

func (f *fakeRegistry) has(repo, tag string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, ok := f.tags[repo+":"+tag]
	return ok
}

type fakeStore struct {
	apps      []db.ListAllAppsRow
	builds    map[uuid.UUID][]db.ListSuccessfulBuildsForAppRow
	protected []string
	inflight  int64
	pruned    []uuid.UUID
	pendingGC int64
	requeued  int
}

func (s *fakeStore) CountInflightDeployments(context.Context) (int64, error) { return s.inflight, nil }
func (s *fakeStore) ListAllApps(context.Context) ([]db.ListAllAppsRow, error) {
	return s.apps, nil
}
func (s *fakeStore) ListSuccessfulBuildsForApp(_ context.Context, id uuid.UUID) ([]db.ListSuccessfulBuildsForAppRow, error) {
	return s.builds[id], nil
}
func (s *fakeStore) ListProtectedImageRefs(context.Context, time.Time) ([]string, error) {
	return s.protected, nil
}
func (s *fakeStore) MarkBuildImagePruned(_ context.Context, id uuid.UUID) error {
	s.pruned = append(s.pruned, id)
	s.pendingGC++
	return nil
}
func (s *fakeStore) CountImagesPrunedAfterLastGC(context.Context) (int64, error) {
	return s.pendingGC, nil
}
func (s *fakeStore) InsertDelayedJobIfNoneQueued(context.Context, db.InsertDelayedJobIfNoneQueuedParams) (int64, error) {
	s.requeued++
	return int64(s.requeued), nil
}

// fixture makes one app with n successful builds (newest first), tags "t0"
// (newest) to "t<n-1>" in the registry, and a live deployment on the oldest.
func fixture(t *testing.T, n int) (*Runner, *fakeStore, *fakeRegistry, *dockerx.Fake) {
	t.Helper()
	reg := newFakeRegistry(t)
	app := uuid.New()
	st := &fakeStore{
		apps:   []db.ListAllAppsRow{{ID: app, Slug: "web", Status: "active", ProjectSlug: "proj"}},
		builds: map[uuid.UUID][]db.ListSuccessfulBuildsForAppRow{},
	}
	for i := 0; i < n; i++ {
		tag := fmt.Sprintf("t%d", i)
		reg.tags["proj/web:"+tag] = "sha256:d" + tag
		st.builds[app] = append(st.builds[app], db.ListSuccessfulBuildsForAppRow{
			ID: uuid.New(), ImageRef: pgtype.Text{String: "registry:5000/proj/web:" + tag, Valid: true},
		})
	}
	// The live deployment runs the OLDEST image.
	st.protected = []string{"registry:5000/proj/web:t" + fmt.Sprint(n-1)}

	dk := &dockerx.Fake{}
	if _, err := dk.EnsureNetwork(context.Background(), dockerx.NetworkSpec{ProjectID: "x", SubnetIndex: 1}); err != nil {
		t.Fatal(err)
	}
	if _, err := dk.CreateAndStart(context.Background(), dockerx.ContainerSpec{
		Name: "modulo-registry-1", Image: "registry:2.8.3", Network: "proj_x", Labels: map[string]string{composeServiceLabel: "registry"},
	}); err != nil {
		t.Fatal(err)
	}
	dk.Calls = nil
	r := &Runner{
		Store: st, Docker: dk, Log: slog.New(slog.DiscardHandler), Keep: 5,
		Registry: &Registry{Base: reg.srv.URL, User: "agent", Password: config.NewSecret("pw")},
		UpPoll:   time.Millisecond, UpTimeout: time.Second,
	}
	return r, st, reg, dk
}

func TestKeepsFiveNewestPlusLive(t *testing.T) {
	r, st, reg, dk := fixture(t, 8)
	dk.Images["registry:5000/proj/web:t5"] = true
	dk.Images["registry:5000/proj/web:t6"] = true
	if err := r.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, tag := range []string{"t0", "t1", "t2", "t3", "t4", "t7"} {
		if !reg.has("proj/web", tag) {
			t.Errorf("tag %s was deleted, want kept (5 newest, or live)", tag)
		}
	}
	for _, tag := range []string{"t5", "t6"} {
		if reg.has("proj/web", tag) {
			t.Errorf("tag %s should be deleted", tag)
		}
	}
	if len(st.pruned) != 2 {
		t.Errorf("builds marked pruned = %d, want 2", len(st.pruned))
	}
	// Host images of the pruned refs were removed.
	if got := dk.CallsTo("RemoveImage"); len(got) != 2 {
		t.Errorf("RemoveImage calls = %v", got)
	}
	// GC order: stop, run, start.
	assertOrder(t, dk, "StopContainer modulo-registry-1", "RunOneOff "+gcName, "StartContainer modulo-registry-1")
	spec := dk.Specs[len(dk.Specs)-1]
	if spec.Image != "registry:2.8.3" || len(spec.Mounts) != 1 || spec.Mounts[0].Source != "modulo-registry" ||
		spec.Network != "none" || spec.CapDrop[0] != "ALL" || !spec.NoNewPrivileges ||
		strings.Join(spec.Cmd, " ") != "garbage-collect /etc/docker/registry/config.yml" {
		t.Errorf("gc spec: %+v", spec)
	}
}

func TestSharedDigestWithKeptTagIsNotDeleted(t *testing.T) {
	r, _, reg, _ := fixture(t, 7)
	reg.tags["proj/web:t5"] = reg.tags["proj/web:t0"] // same image content as a kept tag
	if err := r.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !reg.has("proj/web", "t5") || !reg.has("proj/web", "t0") {
		t.Error("a manifest shared with a kept tag was deleted")
	}
}

func TestRecentDeploymentsAreProtected(t *testing.T) {
	r, _, reg, _ := fixture(t, 8)
	// t5 was deployed in the last 24 hours (ListProtectedImageRefs returns it).
	r.Store.(*fakeStore).protected = append(r.Store.(*fakeStore).protected, "registry:5000/proj/web:t5")
	if err := r.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !reg.has("proj/web", "t5") {
		t.Error("a recently deployed image was deleted")
	}
	if reg.has("proj/web", "t6") {
		t.Error("t6 should have been deleted")
	}
}

func TestDeletingAppsAreSkipped(t *testing.T) {
	r, st, reg, _ := fixture(t, 8)
	st.apps[0].Status = "deleting"
	if err := r.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(reg.deleted) != 0 {
		t.Errorf("deleted %v for an app being deleted", reg.deleted)
	}
}

func TestInFlightDeploymentDefersTheJob(t *testing.T) {
	r, st, reg, dk := fixture(t, 8)
	st.inflight = 1
	if err := r.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if st.requeued != 1 {
		t.Errorf("requeued = %d, want 1", st.requeued)
	}
	if len(reg.deleted) != 0 || len(dk.Calls) != 0 {
		t.Errorf("nothing must run while a deploy is in flight: deleted=%v calls=%v", reg.deleted, dk.Calls)
	}
}

func TestGCFailureStillRestartsRegistry(t *testing.T) {
	r, _, _, dk := fixture(t, 8)
	dk.OneOffExit = 1
	dk.OneOffLogs = "boom"
	err := r.Run(context.Background())
	if err == nil || !strings.Contains(err.Error(), "exited 1") {
		t.Fatalf("want a loud failure, got %v", err)
	}
	assertOrder(t, dk, "StopContainer modulo-registry-1", "RunOneOff "+gcName, "StartContainer modulo-registry-1")
	if !dk.Containers["modulo-registry-1"].Running {
		t.Error("registry left stopped")
	}
}

func TestGCRunErrorStillRestartsRegistry(t *testing.T) {
	r, _, _, dk := fixture(t, 8)
	dk.Fail["RunOneOff"] = errors.New("docker down")
	if err := r.Run(context.Background()); err == nil {
		t.Fatal("want an error")
	}
	if !dk.Containers["modulo-registry-1"].Running {
		t.Error("registry left stopped")
	}
}

func TestWaitsForRegistryToAnswer(t *testing.T) {
	r, _, reg, _ := fixture(t, 8)
	reg.downFor = 0
	if err := r.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	// Now the registry is slow to come back: first two /v2/ calls fail.
	r2, _, reg2, _ := fixture(t, 8)
	reg2.downFor = 2
	if err := r2.Run(context.Background()); err != nil {
		t.Fatalf("should wait for /v2/: %v", err)
	}
	// And one that never comes back fails loudly.
	r3, _, reg3, _ := fixture(t, 8)
	reg3.downFor = 1 << 30
	r3.UpTimeout = 20 * time.Millisecond
	if err := r3.Run(context.Background()); err == nil || !strings.Contains(err.Error(), "did not answer") {
		t.Fatalf("want did-not-answer error, got %v", err)
	}
}

func TestNothingToDoSkipsGC(t *testing.T) {
	r, _, _, dk := fixture(t, 3)
	if err := r.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(dk.CallsTo("StopContainer")) != 0 {
		t.Error("registry stopped with nothing to collect")
	}
}

func TestGCRunsWhenEarlierRunDeletedButNeverCollected(t *testing.T) {
	r, st, _, dk := fixture(t, 3)
	st.pendingGC = 2 // a previous run marked images pruned but its GC failed
	if err := r.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	assertOrder(t, dk, "StopContainer modulo-registry-1", "RunOneOff "+gcName, "StartContainer modulo-registry-1")
}

func TestSplitRef(t *testing.T) {
	for in, want := range map[string][2]string{
		"registry:5000/p/a:abc":     {"p/a", "abc"},
		"127.0.0.1:5000/p/a:abc123": {"p/a", "abc123"},
	} {
		repo, tag, ok := splitRef(in)
		if !ok || repo != want[0] || tag != want[1] {
			t.Errorf("splitRef(%q) = %q %q %v", in, repo, tag, ok)
		}
	}
	for _, bad := range []string{"nohost", "host/p/a", "host/p/a:"} {
		if _, _, ok := splitRef(bad); ok {
			t.Errorf("splitRef(%q) should fail", bad)
		}
	}
}

func TestLastSlot(t *testing.T) {
	utc := func(s string) time.Time {
		v, err := time.Parse("2006-01-02 15:04", s)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	for now, want := range map[string]string{
		"2026-12-06 21:30": "2026-12-06 21:30", // Sunday, exactly at the slot
		"2026-12-06 21:29": "2026-11-29 21:30",
		"2026-12-06 23:59": "2026-12-06 21:30",
		"2026-12-07 10:00": "2026-12-06 21:30", // Monday
		"2026-12-12 10:00": "2026-12-06 21:30", // Saturday
	} {
		if got := LastSlot(utc(now)); !got.Equal(utc(want)) {
			t.Errorf("LastSlot(%s) = %s, want %s", now, got.Format("2006-01-02 15:04"), want)
		}
	}
}

func assertOrder(t *testing.T, dk *dockerx.Fake, want ...string) {
	t.Helper()
	pos := -1
	for _, w := range want {
		found := -1
		for i := pos + 1; i < len(dk.Calls); i++ {
			if dk.Calls[i] == w {
				found = i
				break
			}
		}
		if found < 0 {
			t.Fatalf("call %q not found after position %d in %v", w, pos, dk.Calls)
		}
		pos = found
	}
}
