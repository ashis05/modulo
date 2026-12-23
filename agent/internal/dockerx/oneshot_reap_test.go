package dockerx

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/moby/moby/client"
)

// fakeDaemon is the slice of the Docker API a one-shot create touches. A
// create can be held (gate) so the container appears only when the test says.
type fakeDaemon struct {
	mu         sync.Mutex
	containers map[string]fakeCtr // id -> container
	listsEmpty int                // label lists that found nothing
	deleted    []string
	gate       chan struct{} // create waits for this to close; nil = no wait
	conflict   bool          // create answers 409
	nextID     int
}

type fakeCtr struct {
	name   string
	labels map[string]string
}

var apiPrefix = regexp.MustCompile(`^/v[0-9.]+`)

func (f *fakeDaemon) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := apiPrefix.ReplaceAllString(r.URL.Path, "")
	switch {
	case path == "/_ping":
		w.Header().Set("API-Version", "1.50")
		w.Header().Set("OSType", "linux")
		w.WriteHeader(200)
	case path == "/containers/create" && r.Method == http.MethodPost:
		var body struct{ Labels map[string]string }
		_ = json.NewDecoder(r.Body).Decode(&body)
		if f.conflict {
			http.Error(w, `{"message":"Conflict. The container name is already in use"}`, http.StatusConflict)
			return
		}
		if f.gate != nil {
			<-f.gate
		}
		f.mu.Lock()
		f.nextID++
		id := "ctr" + string(rune('a'+f.nextID))
		f.containers[id] = fakeCtr{name: r.URL.Query().Get("name"), labels: body.Labels}
		f.mu.Unlock()
		w.WriteHeader(201)
		_ = json.NewEncoder(w).Encode(map[string]any{"Id": id, "Warnings": []string{}})
	case path == "/containers/json":
		want := labelFilters(r.URL.Query().Get("filters"))
		f.mu.Lock()
		defer f.mu.Unlock()
		out := []map[string]any{}
		for id, c := range f.containers {
			ok := true
			for _, w := range want {
				k, v, has := strings.Cut(w, "=")
				got, present := c.labels[k]
				if !present || (has && got != v) {
					ok = false
				}
			}
			if ok {
				out = append(out, map[string]any{"Id": id, "Names": []string{"/" + c.name}, "Labels": c.labels, "State": "created", "Image": "img"})
			}
		}
		if len(out) == 0 && len(want) > 0 {
			f.listsEmpty++
		}
		_ = json.NewEncoder(w).Encode(out)
	case strings.HasPrefix(path, "/containers/") && r.Method == http.MethodDelete:
		id := strings.TrimPrefix(path, "/containers/")
		f.mu.Lock()
		defer f.mu.Unlock()
		if _, ok := f.containers[id]; !ok {
			http.Error(w, `{"message":"No such container"}`, http.StatusNotFound)
			return
		}
		delete(f.containers, id)
		f.deleted = append(f.deleted, id)
		w.WriteHeader(204)
	default:
		http.Error(w, `{"message":"unexpected `+r.Method+" "+path+`"}`, http.StatusNotImplemented)
	}
}

// labelFilters reads the label entries of a Docker "filters" query value.
func labelFilters(raw string) []string {
	var asMap map[string]map[string]bool
	if json.Unmarshal([]byte(raw), &asMap) == nil {
		var out []string
		for k := range asMap["label"] {
			out = append(out, k)
		}
		return out
	}
	var asList map[string][]string
	_ = json.Unmarshal([]byte(raw), &asList)
	return asList["label"]
}

func newFakeClient(t *testing.T, f *fakeDaemon) *Client {
	t.Helper()
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	c, err := client.New(client.WithHost("tcp://" + strings.TrimPrefix(srv.URL, "http://")))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return &Client{c: c, reapWindow: 5 * time.Second, reapInterval: 10 * time.Millisecond}
}

func (f *fakeDaemon) snapshot() (n int, empty int, deleted []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.containers), f.listsEmpty, append([]string(nil), f.deleted...)
}

// The daemon finishes the create only after the first removal attempt found
// nothing: the container must still be removed, by id, and a bystander that
// carries other labels (or this call's name) must be left alone.
func TestAbandonedCreateIsRemovedWhenTheDaemonIsSlow(t *testing.T) {
	f := &fakeDaemon{containers: map[string]fakeCtr{
		"bystander": {name: "helper-1", labels: map[string]string{"modulo.dbq": "1"}},
	}, gate: make(chan struct{})}
	d := newFakeClient(t, f)

	spec := ContainerSpec{Name: "helper-1", Image: "img", Labels: map[string]string{"modulo.dbq": "1"}}
	start := time.Now()
	_, _, err := d.RunOneShot(context.Background(), spec, nil, 1<<10, 150*time.Millisecond)
	if !errors.Is(err, ErrOneShotDeadline) {
		t.Fatalf("err = %v, want ErrOneShotDeadline", err)
	}
	if took := time.Since(start); took > 2*time.Second {
		t.Fatalf("the caller waited %v; it must return at its deadline", took)
	}
	if _, has := spec.Labels[LabelOneShot]; has {
		t.Fatal("the caller's label map was modified")
	}

	// Wait until a removal attempt has certainly run and found nothing, then
	// let the daemon finish the create.
	waitFor(t, func() bool { _, empty, _ := f.snapshot(); return empty >= 2 })
	close(f.gate)
	waitFor(t, func() bool { _, _, del := f.snapshot(); return len(del) == 1 })
	if !d.waitReapers(3 * time.Second) {
		t.Fatal("the cleanup did not end after removing the container")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.containers["bystander"]; !ok {
		t.Fatal("the bystander container was removed")
	}
	if len(f.containers) != 1 {
		t.Fatalf("containers left = %d, want only the bystander", len(f.containers))
	}
	if f.deleted[0] == "bystander" {
		t.Fatal("removed the wrong container")
	}
}

// A create that fails on a name conflict never made a container of ours:
// nothing is listed or removed.
func TestNameConflictIsLeftAlone(t *testing.T) {
	f := &fakeDaemon{containers: map[string]fakeCtr{
		"theirs": {name: "helper-1", labels: map[string]string{"modulo.dbq": "1"}},
	}, conflict: true}
	d := newFakeClient(t, f)
	_, _, err := d.RunOneShot(context.Background(), ContainerSpec{Name: "helper-1", Image: "img"}, nil, 1<<10, 5*time.Second)
	if !errors.Is(err, ErrOneShotNotStarted) {
		t.Fatalf("err = %v, want ErrOneShotNotStarted", err)
	}
	if !d.waitReapers(time.Second) {
		t.Fatal("a cleanup ran for a conflict")
	}
	n, empty, del := f.snapshot()
	if n != 1 || len(del) != 0 || empty != 0 {
		t.Fatalf("containers=%d deleted=%v lists=%d; the other container must be untouched", n, del, empty)
	}
}

// The cleanup is bounded: a create the daemon never finishes ends it at the window.
func TestCleanupEndsAtItsWindow(t *testing.T) {
	f := &fakeDaemon{containers: map[string]fakeCtr{}, gate: make(chan struct{})}
	d := newFakeClient(t, f)
	d.reapWindow = 200 * time.Millisecond
	_, _, err := d.RunOneShot(context.Background(), ContainerSpec{Name: "x", Image: "img"}, nil, 1<<10, 50*time.Millisecond)
	if !errors.Is(err, ErrOneShotDeadline) {
		t.Fatalf("err = %v", err)
	}
	if !d.waitReapers(3 * time.Second) {
		t.Fatal("the cleanup outlived its window")
	}
	close(f.gate)
}

// The startup sweep removes tagged containers and only those.
func TestSweepOneShotsRemovesOnlyTagged(t *testing.T) {
	f := &fakeDaemon{containers: map[string]fakeCtr{
		"a":     {name: "a", labels: map[string]string{LabelOneShot: "tok"}},
		"other": {name: "b", labels: map[string]string{"modulo.dbq": "1"}},
	}}
	d := newFakeClient(t, f)
	n, err := d.SweepOneShots(context.Background())
	if err != nil || n != 1 {
		t.Fatalf("n=%d err=%v", n, err)
	}
	if left, _, del := f.snapshot(); left != 1 || len(del) != 1 || del[0] != "a" {
		t.Fatalf("left=%d deleted=%v", left, del)
	}
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not reached in time")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// A release-command container left by a crash carries the
// one-shot tag (every RunOneShot* call adds it), so the startup sweep removes it
// even though it also carries the app's labels.
func TestSweepOneShotsRemovesAStrayReleaseContainer(t *testing.T) {
	f := &fakeDaemon{containers: map[string]fakeCtr{
		"rel": {name: "modulo-release-web-1234abcd", labels: map[string]string{
			LabelOneShot: "tok", "modulo.app": "web", "modulo.deployment": "d", "modulo.release": "1"}},
		"app": {name: "modulo-web-1234abcd", labels: map[string]string{"modulo.app": "web", "modulo.deployment": "d"}},
	}}
	d := newFakeClient(t, f)
	n, err := d.SweepOneShots(context.Background())
	if err != nil || n != 1 {
		t.Fatalf("n=%d err=%v", n, err)
	}
	if left, _, del := f.snapshot(); left != 1 || len(del) != 1 || del[0] != "rel" {
		t.Fatalf("left=%d deleted=%v", left, del)
	}
}
