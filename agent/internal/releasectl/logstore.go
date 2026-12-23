package releasectl

import (
	"context"
	"fmt"

	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/agent/internal/logsink"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

// logStore is a logsink.Store over release_log_lines, so the output of a
// rollback command or a restore is cleaned and capped by the same sink as every
// other log. The notification channel is release_logs; the payload is the run id.
type logStore struct{ pool *pgxpool.Pool }

var _ logsink.Store = logStore{}

// WriteBatch copies the lines in and notifies, in one transaction.
func (s logStore) WriteBatch(ctx context.Context, runID uuid.UUID, lines []logsink.Line) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin release log batch: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	params := make([]db.InsertReleaseLogLinesParams, len(lines))
	for i, l := range lines {
		params[i] = db.InsertReleaseLogLinesParams{RunID: runID, Seq: l.Seq, Ts: l.Ts, Line: l.Text}
	}
	if _, err := db.New(tx).InsertReleaseLogLines(ctx, params); err != nil {
		return fmt.Errorf("insert release log lines: %w", err)
	}
	if _, err := tx.Exec(ctx, `SELECT pg_notify('release_logs', $1)`, runID.String()); err != nil {
		return fmt.Errorf("notify release_logs: %w", err)
	}
	return tx.Commit(ctx)
}

// Notify sends a bare notification (after the run row is final).
func (s logStore) Notify(ctx context.Context, runID uuid.UUID) error {
	_, err := s.pool.Exec(ctx, `SELECT pg_notify('release_logs', $1)`, runID.String())
	return err
}
