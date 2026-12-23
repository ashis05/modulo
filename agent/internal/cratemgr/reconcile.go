package cratemgr

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/agent/internal/garage"
	"github.com/ashis05/modulo/agent/internal/keylock"
	"github.com/ashis05/modulo/contracts"
	"github.com/jackc/pgx/v5"
)

// HandleReconcile is the crate_reconcile job (a system job; the agent also runs it
// itself at start and every ReconcileEvery).
func (s *Service) HandleReconcile(ctx context.Context, _ db.Job) error {
	if !s.Configured() {
		return errNotConfigured
	}
	// A queued job (the panel queues one after a quota change) waits for a running pass
	// instead of skipping, so its change is applied by a pass that starts after it.
	s.passMu.Lock()
	defer s.passMu.Unlock()
	return s.reconcileLocked(ctx)
}

// Reconcile is one pass, in this order:
//
//  1. the single-node layout
//  2. Garage's key list is read FIRST, then the rows (every key is sealed into a row before
//     it is imported, so a key in the list is always in the rows read after it); a key
//     named modulo-* that no row names is deleted: the database cannot call Garage when an
//     app or a project row cascades, so this is what revokes those keys
//  3. each crate, under its lock (a busy crate is skipped): deleting crates are finished;
//     ready crates are healed from the sealed rows (a missing bucket is recreated, empty;
//     missing keys are imported again; quotas, permissions and CORS are re-applied);
//     revoking links are finished
//  4. rotated keys that are due are deleted
//  5. s3.yml is written while a crate is ready and removed when none is
//
// One problem does not stop the rest; the errors come back joined.
func (s *Service) Reconcile(ctx context.Context) error {
	if !s.passMu.TryLock() {
		return nil
	}
	defer s.passMu.Unlock()
	return s.reconcileLocked(ctx)
}

func (s *Service) reconcileLocked(ctx context.Context) error {
	if err := s.EnsureLayout(ctx); err != nil {
		return err
	}
	keys, err := s.Garage.ListKeys(ctx)
	if err != nil {
		return fmt.Errorf("list keys: %w", err)
	}
	buckets, err := s.Store.ListBucketsForReconcile(ctx)
	if err != nil {
		return fmt.Errorf("list crates: %w", err)
	}
	links, err := s.Store.ListBucketLinksForReconcile(ctx)
	if err != nil {
		return fmt.Errorf("list links: %w", err)
	}
	var errs []error
	if err := s.deleteOrphanKeys(ctx, keys, buckets, links); err != nil {
		errs = append(errs, err)
	}
	for _, row := range buckets {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err := s.reconcileCrate(ctx, row); err != nil {
			s.logFail("crate_reconcile", row.ID.String(), err)
			errs = append(errs, fmt.Errorf("crate %s: %w", row.ID, err))
		}
	}
	if err := s.retireDue(ctx); err != nil {
		errs = append(errs, err)
	}
	if err := s.SyncRoute(ctx); err != nil {
		errs = append(errs, fmt.Errorf("route: %w", err))
	}
	return errors.Join(errs...)
}

// deleteOrphanKeys deletes Modulo's keys (name starts with modulo-) that no row names.
func (s *Service) deleteOrphanKeys(ctx context.Context, keys []garage.KeySummary, buckets []db.Bucket, links []db.BucketLink) error {
	keep := map[string]bool{}
	for _, b := range buckets {
		keep[b.GarageKeyID.String] = true
	}
	for _, l := range links {
		keep[l.GarageKeyID.String] = true
		keep[l.RetiringKeyID.String] = true
	}
	var errs []error
	for _, k := range keys {
		if !strings.HasPrefix(k.Name, s.keyPrefix()) || keep[k.ID] {
			continue
		}
		if err := s.Garage.DeleteKey(ctx, k.ID); err != nil && !garage.IsNotFound(err) {
			errs = append(errs, step("delete orphan key", err))
			continue
		}
		s.log().Info("deleted a Garage key no crate or link names")
	}
	return errors.Join(errs...)
}

func (s *Service) reconcileCrate(ctx context.Context, row db.Bucket) error {
	lctx, unlock, ok, err := keylock.TryVia(ctx, s.Locker, lockKey(row.ID))
	if err != nil {
		return fmt.Errorf("lock crate: %w", err)
	}
	if !ok {
		return nil // a job is working on it
	}
	defer unlock()
	// Re-read under the lock: a job may have changed it since the list.
	row, err = s.Store.GetBucket(lctx, row.ID)
	if err != nil {
		if isNoRows(err) {
			return nil
		}
		return fmt.Errorf("load crate: %w", err)
	}
	switch contracts.CrateStatus(row.Status) {
	case contracts.CrateDeleting:
		return s.purge(lctx, row)
	case contracts.CrateReady:
		return s.healReady(lctx, row)
	}
	return nil // creating and error belong to their job (and to Retry)
}

// healReady makes Garage match a ready crate and its links.
func (s *Service) healReady(ctx context.Context, row db.Bucket) error {
	var errs []error
	row, gb, err := s.convergeForReconcile(ctx, row)
	if err != nil {
		return err
	}
	links, err := s.Store.ListBucketLinksForBucket(ctx, row.ID)
	if err != nil {
		return step("list links", err)
	}
	for _, l := range links {
		if err := s.reconcileLink(ctx, row, gb, l); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// convergeForReconcile is converge plus the free-space floor on a quota increase: a
// raise is not applied while the data volume is low (the row's error says why).
func (s *Service) convergeForReconcile(ctx context.Context, row db.Bucket) (db.Bucket, garage.Bucket, error) {
	gb, err := s.Garage.GetBucketByAlias(ctx, row.S3Name.String)
	if err == nil && gb.MaxSize != nil && quotaBytes(row) > *gb.MaxSize {
		low, lerr := s.lowDisk(ctx)
		if lerr != nil {
			return row, gb, step("disk check", lerr)
		}
		if low {
			_, _ = s.Store.SetBucketError(ctx, db.SetBucketErrorParams{ID: row.ID, Error: text(lowQuotaText)})
			// Keep the quota Garage has: converge only for the rest.
			row.QuotaMb = int32(*gb.MaxSize >> 20)
		}
	} else if err == nil && row.Error.Valid && row.Error.String == lowQuotaText {
		_, _ = s.Store.SetBucketError(ctx, db.SetBucketErrorParams{ID: row.ID})
	}
	row, gb, err = s.converge(ctx, row)
	if err != nil {
		return row, gb, err
	}
	return row, gb, nil
}

const lowQuotaText = "The server is low on disk space, so the larger quota was not applied yet."

// reconcileLink heals one link: revoking links are finished, ready links get their key
// back (from the sealed row) with read and write on this bucket only.
func (s *Service) reconcileLink(ctx context.Context, row db.Bucket, gb garage.Bucket, l db.BucketLink) error {
	switch contracts.CrateLinkStatus(l.Status) {
	case contracts.CrateLinkRevoking:
		return s.revokeLink(ctx, l)
	case contracts.CrateLinkReady:
		l, _, err := s.ensureLinkKey(ctx, l)
		if err != nil {
			return step("link key", err)
		}
		// The bucket's key list tells whether the permissions are already right.
		for _, k := range gb.Keys {
			if k.AccessKeyID == l.GarageKeyID.String && k.Perms == linkPerms {
				return nil
			}
		}
		if err := s.Garage.AllowBucketKey(ctx, gb.ID, l.GarageKeyID.String, linkPerms); err != nil {
			return step("link key access", err)
		}
		// A leftover owner right (it must never be there) is removed.
		return s.dropOwner(ctx, gb.ID, l.GarageKeyID.String)
	}
	return nil // pending and failed belong to their job
}

func isNoRows(err error) bool { return errors.Is(err, pgx.ErrNoRows) }
