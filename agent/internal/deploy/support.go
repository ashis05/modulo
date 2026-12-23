package deploy

import (
	"context"
	"fmt"
	"time"

	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/agent/internal/logsink"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

// EnvLoader returns an app's decrypted environment (project variables with
// the app's own on top). The real loader uses the agent's key;
// the values it returns must never be logged. A value that cannot be opened
// must come back as *EnvValueError so the deploy fails with a plain message
// instead of retrying.
type EnvLoader interface {
	LoadEnv(ctx context.Context, appID uuid.UUID) (map[string]string, error)
}

// EnvValueError is a variable whose stored value could not be decrypted.
type EnvValueError struct{ Key string }

func (e *EnvValueError) Error() string {
	return fmt.Sprintf("Could not open the value of %s. Set it again.", e.Key)
}

// DatabaseNotReadyError is a linked database that cannot be injected: it is in
// error, being deleted, or still starting after the wait (6.10). It carries no
// URL or password. Detail is the database row's own plain-text error or a fixed
// phrase.
type DatabaseNotReadyError struct {
	Slug   string
	Status string
	Detail string
}

func (e *DatabaseNotReadyError) Error() string {
	if e.Status == "error" {
		return fmt.Sprintf("Database `%s` is not ready (error: %s). Fix it on the Databases page, then redeploy.", e.Slug, e.Detail)
	}
	return fmt.Sprintf("Database `%s` is not ready (%s). Fix it on the Databases page, then redeploy.", e.Slug, e.Detail)
}

// CrateNotReadyError is a linked crate that cannot be injected: its link is still being
// made after the wait, failed, or the crate is in error or being deleted. It
// carries no key, endpoint or secret. Detail is a fixed phrase.
type CrateNotReadyError struct {
	Slug   string
	Status string
	Detail string
}

func (e *CrateNotReadyError) Error() string {
	return fmt.Sprintf("Crate `%s` is not ready (%s). Fix it on the Crates page, then redeploy.", e.Slug, e.Detail)
}

// EnvOverlayLoader is an optional extension of EnvLoader. Besides the
// environment it reports the extra values the deploy log must redact (a
// database password that is only part of a URL) and notes to print (names only).
type EnvOverlayLoader interface {
	LoadEnvOverlay(ctx context.Context, appID uuid.UUID) (env map[string]string, secrets []string, notes []string, err error)
}

// NopEnv loads no variables; the default until the real loader is wired in.
type NopEnv struct{}

func (NopEnv) LoadEnv(context.Context, uuid.UUID) (map[string]string, error) { return nil, nil }

// LogTailer is implemented by the real Docker client: the last lines of a
// container's output, for the failure text. The Docker interface stays as the
// deploy code uses it, so this is asked for with a type assertion.
type LogTailer interface {
	Logs(ctx context.Context, name string, tail int) (string, error)
}

// Clock lets tests skip the 2 s reload wait and the 30 s grace period.
type Clock interface {
	Sleep(ctx context.Context, d time.Duration) error
}

type realClock struct{}

func (realClock) Sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// LogStore writes a deployment's log into deployment_log_lines and tells
// followers with pg_notify('deploy_logs', deployment_id). It satisfies
// logsink.Store (the "build id" argument is the deployment id).
type LogStore struct{ Pool *pgxpool.Pool }

var _ logsink.Store = LogStore{}

// WriteBatch copies the lines in and notifies, in one transaction.
func (s LogStore) WriteBatch(ctx context.Context, deploymentID uuid.UUID, lines []logsink.Line) error {
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin deploy log batch: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	params := make([]db.InsertDeploymentLogLinesParams, len(lines))
	for i, l := range lines {
		params[i] = db.InsertDeploymentLogLinesParams{DeploymentID: deploymentID, Seq: l.Seq, Ts: l.Ts, Line: l.Text}
	}
	if _, err := db.New(tx).InsertDeploymentLogLines(ctx, params); err != nil {
		return fmt.Errorf("insert deploy log lines: %w", err)
	}
	if _, err := tx.Exec(ctx, `SELECT pg_notify('deploy_logs', $1)`, deploymentID.String()); err != nil {
		return fmt.Errorf("notify deploy_logs: %w", err)
	}
	return tx.Commit(ctx)
}

// Notify sends a bare notification (after the deployment row is final).
func (s LogStore) Notify(ctx context.Context, deploymentID uuid.UUID) error {
	_, err := s.Pool.Exec(ctx, `SELECT pg_notify('deploy_logs', $1)`, deploymentID.String())
	return err
}
