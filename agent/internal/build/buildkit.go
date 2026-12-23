package build

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"

	"github.com/ashis05/modulo/agent/internal/logsink"
	"github.com/ashis05/modulo/contracts"
	"github.com/docker/cli/cli/config/types"
	"github.com/moby/buildkit/client"
	"github.com/moby/buildkit/session"
	"github.com/moby/buildkit/session/auth/authprovider"
	"github.com/opencontainers/go-digest"
	"github.com/tonistiigi/fsutil"
)

// RailpackFrontendImage is the BuildKit frontend that turns a Railpack plan
// into a build. Keep its tag equal to RAILPACK_VERSION in agent/Dockerfile.
const RailpackFrontendImage = "ghcr.io/railwayapp/railpack-frontend:v0.45.0"

// PlanFile is the plan's file name inside the plan directory.
const PlanFile = "railpack-plan.json"

// SolveParams is everything one BuildKit build needs.
type SolveParams struct {
	Addr         string
	Mode         contracts.BuildMode
	ContextDir   string
	PlanDir      string // railpack mode: directory holding PlanFile
	PushRef      string // registry:5000/<project>/<app>:<sha>
	RegistryHost string // host part of PushRef, for the auth provider
	RegistryUser string
	RegistryPass string
	Sink         *logsink.Sink
}

// SolveOpt builds the BuildKit client options for p. It is separate from
// Solve so tests can inspect it without a daemon.
func SolveOpt(p SolveParams) (client.SolveOpt, error) {
	ctxFS, err := fsutil.NewFS(p.ContextDir)
	if err != nil {
		return client.SolveOpt{}, fmt.Errorf("open build context: %w", err)
	}
	opt := client.SolveOpt{
		Exports: []client.ExportEntry{{
			Type: client.ExporterImage,
			Attrs: map[string]string{
				"name":              p.PushRef,
				"push":              "true",
				"registry.insecure": "true",
			},
		}},
		LocalMounts: map[string]fsutil.FS{"context": ctxFS},
		// Credentials travel in the session, per build; buildkitd stores none.
		Session: []session.Attachable{registryAuth(p)},
	}
	switch p.Mode {
	case contracts.BuildModeRailpack:
		planFS, err := fsutil.NewFS(p.PlanDir)
		if err != nil {
			return client.SolveOpt{}, fmt.Errorf("open plan dir: %w", err)
		}
		opt.LocalMounts["dockerfile"] = planFS
		opt.Frontend = "gateway.v0"
		opt.FrontendAttrs = map[string]string{"source": RailpackFrontendImage, "filename": PlanFile}
	default:
		opt.LocalMounts["dockerfile"] = ctxFS
		opt.Frontend = "dockerfile.v0"
		opt.FrontendAttrs = map[string]string{"filename": "Dockerfile"}
	}
	return opt, nil
}

func registryAuth(p SolveParams) session.Attachable {
	return authprovider.NewDockerAuthProvider(authprovider.DockerAuthProviderConfig{
		AuthConfigProvider: func(_ context.Context, host string, _ []string, _ authprovider.ExpireCachedAuthCheck) (types.AuthConfig, error) {
			if host == p.RegistryHost {
				return types.AuthConfig{Username: p.RegistryUser, Password: p.RegistryPass}, nil
			}
			return types.AuthConfig{}, nil // anonymous for base images
		},
	})
}

// Solve connects to BuildKit, builds and pushes, streaming progress into the
// sink. A returned error is the build's failure (bad Dockerfile, a failing
// RUN); ErrBuildKitDown wraps failures to reach the daemon, which are
// infrastructure faults.
func Solve(ctx context.Context, p SolveParams) error {
	c, err := client.New(ctx, p.Addr)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrBuildKitDown, err)
	}
	defer c.Close()
	if _, err := c.ListWorkers(ctx); err != nil {
		return fmt.Errorf("%w: %v", ErrBuildKitDown, err)
	}
	opt, err := SolveOpt(p)
	if err != nil {
		return err
	}
	ch := make(chan *client.SolveStatus)
	done := make(chan struct{})
	go func() {
		defer close(done)
		pr := newProgress(p.Sink)
		for st := range ch {
			pr.Handle(st)
		}
		pr.Flush()
	}()
	_, err = c.Solve(ctx, nil, opt, ch)
	<-done // Solve closes ch
	return err
}

// progress turns BuildKit status updates into log lines: a heading per step
// when it first starts, the step's output beneath it.
type progress struct {
	sink    *logsink.Sink
	mu      sync.Mutex
	names   map[digest.Digest]string
	started map[digest.Digest]bool
	errored map[digest.Digest]bool
	writers map[digest.Digest]*logsink.LineWriter
}

func newProgress(s *logsink.Sink) *progress {
	return &progress{
		sink:    s,
		names:   map[digest.Digest]string{},
		started: map[digest.Digest]bool{},
		errored: map[digest.Digest]bool{},
		writers: map[digest.Digest]*logsink.LineWriter{},
	}
}

// Handle processes one status update.
func (p *progress) Handle(st *client.SolveStatus) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, v := range st.Vertexes {
		v.Name = clip(v.Name)
		if v.Name != "" {
			p.names[v.Digest] = v.Name
		}
		if (v.Started != nil || v.Cached) && !p.started[v.Digest] {
			p.started[v.Digest] = true
			h := "==> " + v.Name
			if v.Cached {
				h += " (cached)"
			}
			p.sink.Write(h)
		}
		if v.Error != "" && !p.errored[v.Digest] {
			p.errored[v.Digest] = true
			p.sink.Writef("ERROR: %s: %s", p.names[v.Digest], clip(firstLine(v.Error)))
		}
	}
	for _, l := range st.Logs {
		w := p.writers[l.Vertex]
		if w == nil {
			w = p.sink.Writer()
			p.writers[l.Vertex] = w
		}
		_, _ = w.Write(l.Data)
	}
}

// maxName bounds a step name kept in memory and shown: a name comes from the
// Dockerfile's commands, which can expand variables.
const maxName = 512

func clip(s string) string {
	if len(s) <= maxName {
		return s
	}
	return strings.ToValidUTF8(s[:maxName], "") + "…"
}

// Flush emits partial lines left in the per-step writers.
func (p *progress) Flush() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, w := range p.writers {
		w.Flush()
	}
}

// Prepare runs `railpack prepare` and writes the plan to planOut. It uses a
// clean environment (no tokens, no inherited variables) and logs the tool's
// output.
func Prepare(ctx context.Context, bin, contextDir, planOut string, sink *logsink.Sink) error {
	if err := os.MkdirAll(filepath.Dir(planOut), 0o700); err != nil {
		return fmt.Errorf("make plan dir: %w", err)
	}
	cmd := exec.CommandContext(ctx, bin, "prepare", contextDir, "--plan-out", planOut)
	cmd.Dir = contextDir
	cmd.Env = []string{"PATH=/usr/local/bin:/usr/bin:/bin", "HOME=" + filepath.Dir(planOut), "NO_COLOR=1"}
	w := sink.Writer()
	cmd.Stdout, cmd.Stderr = w, w
	err := cmd.Run()
	w.Flush()
	return err
}
