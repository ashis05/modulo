package dbmgr

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/agent/internal/deps"
	"github.com/ashis05/modulo/agent/internal/dockerx"
	"github.com/ashis05/modulo/agent/internal/keylock"
	"github.com/ashis05/modulo/contracts"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

// UsageEvery is how often sizes, health and quota flags are refreshed.
const UsageEvery = 10 * time.Minute

// Quota thresholds, in percent of databases.disk_quota_mb.
const (
	quotaWarnPct  = 80  // audit row "database.quota_warning", once per crossing
	quotaOverPct  = 100 // over_quota = true; clears below this
	quotaGuardPct = 120 // Postgres only: the soft read-only guard
)

// Audit actions written by the usage loop (system actions: no actor).
const (
	AuditQuotaWarning     = "database.quota_warning"
	AuditQuotaOver        = "database.quota_over"
	AuditReadOnlyGuardOn  = "database.read_only_guard_on"
	AuditReadOnlyGuardOff = "database.read_only_guard_off"
)

// usageStore is the part of *db.Queries the usage loop uses.
type usageStore interface {
	ListDatabasesForReconcile(ctx context.Context) ([]db.Database, error)
	GetDatabase(ctx context.Context, id uuid.UUID) (db.Database, error)
	SetDatabaseHealth(ctx context.Context, arg db.SetDatabaseHealthParams) (int64, error)
	SetDatabaseUsage(ctx context.Context, arg db.SetDatabaseUsageParams) (int64, error)
	InsertAudit(ctx context.Context, arg db.InsertAuditParams) error
}

// usageLoop measures every database: container health, volume bytes and the
// three quota actions.
type usageLoop struct {
	store  usageStore
	docker dockerx.Docker
	sealer Sealer
	locker Locker
	log    *slog.Logger
}

func newUsageLoop(d deps.Deps) *usageLoop {
	u := &usageLoop{store: d.Q, docker: d.Docker, log: d.Log, locker: poolLocker{pool: d.Pool}}
	if d.Secrets != nil {
		u.sealer = d.Secrets
	}
	return u
}

func (u *usageLoop) logger() *slog.Logger {
	if u.log != nil {
		return u.log
	}
	return slog.Default()
}

// StartUsage runs the usage pass now and then every UsageEvery, until ctx ends.
// It is a self-scheduled loop inside the agent, not a queued job, so it needs no
// job-type registration; one failed pass is logged and the next one tries again.
func StartUsage(ctx context.Context, d deps.Deps) {
	if d.Q == nil || d.Docker == nil {
		return
	}
	u := newUsageLoop(d)
	t := time.NewTicker(UsageEvery)
	defer t.Stop()
	for {
		if err := u.Run(ctx); err != nil && ctx.Err() == nil {
			u.logger().Error("database usage pass failed", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// RunUsage is one pass, for callers that want to run it on demand.
func RunUsage(ctx context.Context, d deps.Deps) error { return newUsageLoop(d).Run(ctx) }

// Run is one pass over every ready or error database. One database failing does
// not stop the others.
func (u *usageLoop) Run(ctx context.Context) error {
	rows, err := u.store.ListDatabasesForReconcile(ctx)
	if err != nil {
		return fmt.Errorf("list databases: %w", err)
	}
	if len(rows) == 0 {
		return nil
	}
	sizes, err := u.docker.VolumeSizes(ctx, contracts.LabelDatabase)
	if err != nil {
		return fmt.Errorf("volume sizes: %w", err)
	}
	for _, row := range rows {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err := u.one(ctx, row, sizes); err != nil {
			u.logger().Error("database usage failed", "database_id", row.ID, "err", err)
		}
	}
	return nil
}

func (u *usageLoop) one(ctx context.Context, row db.Database, sizes map[string]int64) error {
	if u.locker != nil {
		lctx, unlock, err := keylock.Via(ctx, u.locker, "database:"+row.ID.String())
		if err != nil {
			return fmt.Errorf("lock: %w", err)
		}
		defer unlock()
		ctx = lctx
		// The row may have changed (deleted, restarting) while we waited.
		fresh, err := u.store.GetDatabase(ctx, row.ID)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("reload: %w", err)
		}
		row = fresh
	}
	if row.Status != string(contracts.DatabaseReady) && row.Status != string(contracts.DatabaseError) {
		return nil
	}
	st, err := u.docker.InspectState(ctx, row.ContainerName.String)
	if err != nil {
		return fmt.Errorf("inspect: %w", err)
	}
	if _, err := u.store.SetDatabaseHealth(ctx, db.SetDatabaseHealthParams{ID: row.ID, Health: string(HealthOf(st))}); err != nil {
		return fmt.Errorf("set health: %w", err)
	}
	size, ok := sizes[row.VolumeName.String]
	if !ok {
		return nil // no volume: reconcile reports it, there is nothing to measure
	}
	return u.quota(ctx, row, st, size)
}

// HealthOf maps a container state to the databases.health value.
func HealthOf(st dockerx.ContainerState) contracts.DatabaseHealth {
	switch {
	case !st.Exists:
		return contracts.DatabaseMissing
	case st.Restarting:
		return contracts.DatabaseStarting
	case !st.Running:
		return contracts.DatabaseStopped
	}
	switch st.Health {
	case "unhealthy":
		return contracts.DatabaseUnhealthy
	case "starting":
		return contracts.DatabaseStarting
	}
	return contracts.DatabaseHealthy
}

// pctAtLeast reports size >= pct percent of the quota, in integers.
func pctAtLeast(size, quotaBytes, pct int64) bool { return size*100 >= quotaBytes*pct }

// quota applies the thresholds. The previous measurement (databases.volume_bytes)
// is what makes "once per crossing" possible; nothing else is stored.
func (u *usageLoop) quota(ctx context.Context, row db.Database, st dockerx.ContainerState, size int64) error {
	quotaBytes := int64(row.DiskQuotaMb) << 20
	var prev int64
	if row.VolumeBytes.Valid {
		prev = row.VolumeBytes.Int64
	}
	if pctAtLeast(size, quotaBytes, quotaWarnPct) && !pctAtLeast(prev, quotaBytes, quotaWarnPct) {
		u.audit(ctx, row, AuditQuotaWarning, size)
	}
	over := pctAtLeast(size, quotaBytes, quotaOverPct)
	if over && !row.OverQuota {
		u.audit(ctx, row, AuditQuotaOver, size)
	}

	guard := row.ReadOnlyGuard
	want := guard
	isPG := row.Kind == string(contracts.DatabasePostgres)
	if isPG {
		switch {
		case pctAtLeast(size, quotaBytes, quotaGuardPct):
			want = true
		case !pctAtLeast(size, quotaBytes, quotaOverPct):
			want = false // below 100%, or the quota was raised
		}
	} else {
		want = false // Redis is bounded by maxmemory, not by a guard
	}
	if want != guard {
		switch {
		case !isPG:
			// A stale flag on a Redis row: nothing to undo in the database.
		case !st.Running:
			want = guard // retry on the next pass
		default:
			// The row changes only after the database did, so a failed exec is retried next pass.
			if err := u.setGuard(ctx, row, want); err != nil {
				u.logger().Error("read-only guard change failed", "database_id", row.ID, "want", want, "err", err)
				want = guard
			} else if want {
				u.audit(ctx, row, AuditReadOnlyGuardOn, size)
			} else {
				u.audit(ctx, row, AuditReadOnlyGuardOff, size)
			}
		}
	}
	_, err := u.store.SetDatabaseUsage(ctx, db.SetDatabaseUsageParams{
		ID: row.ID, VolumeBytes: pgtype.Int8{Int64: size, Valid: true}, OverQuota: over, ReadOnlyGuard: want,
	})
	if err != nil {
		return fmt.Errorf("store usage: %w", err)
	}
	return nil
}

// GuardSQL is what switches the soft read-only guard. ALTER SYSTEM cannot run
// in a transaction block, so psql runs the two statements separately.
func GuardSQL(on bool) string {
	if on {
		return "ALTER SYSTEM SET default_transaction_read_only = on;\nSELECT pg_reload_conf();\n"
	}
	return "ALTER SYSTEM RESET default_transaction_read_only;\nSELECT pg_reload_conf();\n"
}

func (u *usageLoop) setGuard(ctx context.Context, row db.Database, on bool) error {
	_, err := adminExec(ctx, u.docker, u.sealer, row, GuardSQL(on))
	return err
}

func (u *usageLoop) audit(ctx context.Context, row db.Database, action string, size int64) {
	meta, _ := json.Marshal(map[string]any{
		"slug": row.Slug, "kind": row.Kind, "project_id": row.ProjectID.String(),
		"volume_bytes": size, "disk_quota_mb": row.DiskQuotaMb, "via": "usage",
	})
	err := u.store.InsertAudit(ctx, db.InsertAuditParams{
		ProjectID: uuid.NullUUID{UUID: row.ProjectID, Valid: true},
		Action:    action, Target: pgtype.Text{String: row.Slug, Valid: true}, Metadata: meta,
	})
	if err != nil {
		u.logger().Error("audit failed", "action", action, "database_id", row.ID, "err", err)
	}
}
