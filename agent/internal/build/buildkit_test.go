package build

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ashis05/modulo/agent/internal/logsink"
	"github.com/ashis05/modulo/contracts"
	"github.com/google/uuid"
	"github.com/moby/buildkit/client"
	"github.com/opencontainers/go-digest"
)

type capStore struct {
	mu    sync.Mutex
	lines []string
}

func (c *capStore) WriteBatch(_ context.Context, _ uuid.UUID, l []logsink.Line) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, x := range l {
		c.lines = append(c.lines, x.Text)
	}
	return nil
}
func (c *capStore) Notify(context.Context, uuid.UUID) error { return nil }

func TestProgressHeadingsAndLogs(t *testing.T) {
	st := &capStore{}
	sink := logsink.New(st, uuid.New(), logsink.Options{Interval: time.Hour})
	sink.AddSecret("hunter2-registry")
	p := newProgress(sink)
	now := time.Now()
	d1, d2 := digest.FromString("a"), digest.FromString("b")
	p.Handle(&client.SolveStatus{Vertexes: []*client.Vertex{
		{Digest: d1, Name: "[1/2] FROM alpine", Started: &now},
		{Digest: d2, Name: "[2/2] RUN make", Cached: true},
	}})
	// A repeated update must not repeat the heading.
	p.Handle(&client.SolveStatus{
		Vertexes: []*client.Vertex{{Digest: d1, Name: "[1/2] FROM alpine", Started: &now}},
		Logs: []*client.VertexLog{
			{Vertex: d1, Data: []byte("\x1b[32mhello\x1b[0m\nwor")},
			{Vertex: d1, Data: []byte("ld hunter2-registry\n")},
		},
	})
	p.Handle(&client.SolveStatus{Vertexes: []*client.Vertex{{Digest: d2, Name: "[2/2] RUN make", Error: "process \"make\" did not complete\nsecond line"}}})
	p.Flush()
	_ = sink.Close()
	got := strings.Join(st.lines, "|")
	want := "==> [1/2] FROM alpine|==> [2/2] RUN make (cached)|hello|world [redacted]|ERROR: [2/2] RUN make: process \"make\" did not complete"
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}

func TestSolveOpt(t *testing.T) {
	dir := t.TempDir()
	plan := t.TempDir()
	base := SolveParams{
		Addr: "unix:///x", ContextDir: dir, PlanDir: plan,
		PushRef: "registry:5000/proj/app:" + strings.Repeat("a", 40), RegistryHost: "registry:5000",
		RegistryUser: "modulo", RegistryPass: "pw",
	}
	base.Mode = contracts.BuildModeDockerfile
	o, err := SolveOpt(base)
	if err != nil {
		t.Fatal(err)
	}
	if o.Frontend != "dockerfile.v0" || o.LocalMounts["context"] == nil || o.LocalMounts["dockerfile"] == nil {
		t.Errorf("dockerfile opts wrong: %+v", o.FrontendAttrs)
	}
	e := o.Exports[0]
	if e.Type != client.ExporterImage || e.Attrs["push"] != "true" || e.Attrs["name"] != base.PushRef || e.Attrs["registry.insecure"] != "true" {
		t.Errorf("export wrong: %+v", e)
	}
	if len(o.CacheExports) != 0 {
		t.Error("no cache export: buildkitd's own cache only")
	}
	if len(o.Session) != 1 {
		t.Error("registry auth must ride the session")
	}
	base.Mode = contracts.BuildModeRailpack
	o, err = SolveOpt(base)
	if err != nil {
		t.Fatal(err)
	}
	if o.Frontend != "gateway.v0" || o.FrontendAttrs["source"] != RailpackFrontendImage || o.FrontendAttrs["filename"] != PlanFile {
		t.Errorf("railpack opts wrong: %+v", o.FrontendAttrs)
	}
}
