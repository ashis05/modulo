//go:build integration

package build

import (
	"context"
	"os"
	"path/filepath"

	"github.com/ashis05/modulo/agent/internal/deps"
	"github.com/ashis05/modulo/agent/internal/imgcheck"
	"github.com/ashis05/modulo/agent/internal/logsink"
	"github.com/ashis05/modulo/agent/internal/queue"
)

// NewFlowHandler is the build handler with the clone and the BuildKit solve
// replaced, for the cross-package flow test (build_test cannot reach hooks).
func NewFlowHandler(d deps.Deps, solve func(ctx context.Context, p SolveParams) error) queue.Handler {
	h := &handler{d: d, log: d.Log, gitBase: "https://example.invalid", h: hooks{
		Clone: func(_ context.Context, p CloneParams) error {
			if err := os.MkdirAll(p.Dir, 0o755); err != nil {
				return err
			}
			return os.WriteFile(filepath.Join(p.Dir, "Dockerfile"), []byte("FROM scratch"), 0o644)
		},
		Prepare:    nil,
		Solve:      solve,
		CheckImage: imgcheck.ForConfig(d.Config).CheckOnly, // the real check, against the flow's fake registry
		Store:      logsink.PgStore{Pool: d.Pool},
	}}
	return h.run
}
