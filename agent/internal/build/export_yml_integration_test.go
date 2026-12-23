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

// NewFlowHandlerFiles is NewFlowHandler whose fake clone also writes files
// (for example modulo.yml), keyed by path inside the checkout.
func NewFlowHandlerFiles(d deps.Deps, files map[string]string, solve func(ctx context.Context, p SolveParams) error) queue.Handler {
	h := &handler{d: d, log: d.Log, gitBase: "https://example.invalid", h: hooks{
		Clone: func(_ context.Context, p CloneParams) error {
			if err := os.MkdirAll(p.Dir, 0o755); err != nil {
				return err
			}
			all := map[string]string{"Dockerfile": "FROM scratch"}
			for k, v := range files {
				all[k] = v
			}
			for name, body := range all {
				path := filepath.Join(p.Dir, name)
				if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
					return err
				}
				if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
					return err
				}
			}
			return nil
		},
		Solve:      solve,
		CheckImage: imgcheck.ForConfig(d.Config).CheckOnly,
		Store:      logsink.PgStore{Pool: d.Pool},
	}}
	return h.run
}
