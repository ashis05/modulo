// Package deps holds what job handlers receive. It imports no handler
// package, so handlers can depend on it without a cycle.
package deps

import (
	"log/slog"

	"github.com/ashis05/modulo/agent/internal/config"
	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/agent/internal/dockerx"
	"github.com/ashis05/modulo/agent/internal/github"
	"github.com/ashis05/modulo/agent/internal/secrets"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Deps is the shared toolbox passed to every handler constructor.
type Deps struct {
	Pool   *pgxpool.Pool
	Q      *db.Queries
	Config config.Config
	Log    *slog.Logger
	// BuildKitAddr is Config.BuildKitAddr, e.g. unix:///run/buildkit/buildkitd.sock.
	BuildKitAddr string
	// GitHub mints installation tokens, resolves commits and sets statuses.
	GitHub github.API
	// Docker is the agent's only Docker client (nil in tests that don't deploy).
	Docker dockerx.Docker
	// Secrets opens env var values with the agent's key.
	Secrets *secrets.Service
	// Gate makes registry GC exclusive with builds and deploys (nil is a no-op).
	Gate *Gate
}
