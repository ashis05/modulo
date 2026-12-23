package cratemgr

import (
	"context"
	"errors"
	"fmt"

	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/agent/internal/garage"
	"github.com/ashis05/modulo/agent/internal/queue"
	"github.com/ashis05/modulo/contracts"
	"github.com/jackc/pgx/v5"
)

// HandleCreate is the crate_create job. Every step is safe to repeat. The order is
// (CORS can only be set while the browse key is owner):
//
//  1. layout (idempotent), free-space floor
//  2. the Garage bucket (global alias = the row's s3_name) and its quotas
//  3. the browse key: sealed into the row FIRST, then imported
//  4. the browse key gets read and write; owner only while CORS is set, then removed
//  5. the row becomes ready; s3.yml is written when this is the first ready crate
func (s *Service) HandleCreate(ctx context.Context, job db.Job) error {
	ctx, row, unlock, err := s.loadCrate(ctx, job, "crate_create")
	if err != nil || unlock == nil {
		return err
	}
	defer unlock()
	switch row.Status {
	case string(contracts.CrateCreating), string(contracts.CrateError):
	case string(contracts.CrateReady):
		return step("route", s.SyncRoute(ctx))
	default:
		s.log().Info("crate_create: nothing to do", "crate_id", row.ID, "status", row.Status)
		return nil
	}
	// Always a requester with the right role; a job without one fails closed.
	if err := s.authorize(ctx, job, row.ProjectID, "crate.add"); err != nil {
		return err
	}

	if err := s.create(ctx, row, job); err != nil {
		if ctx.Err() == nil {
			_, _ = s.transition(context.WithoutCancel(ctx), row.ID, str(string(contracts.CrateCreating), string(contracts.CrateError)), contracts.CrateError, failMessage("Create", err))
		}
		if c := Code(err); c != "" {
			s.log().Error("crate_create failed", "crate_id", row.ID, "code", c)
		} else {
			s.log().Error("crate_create failed", "crate_id", row.ID, "err", err)
		}
		if errors.Is(err, errLowDisk) {
			return queue.Permanent(err)
		}
		return err
	}
	return nil
}

func (s *Service) create(ctx context.Context, row db.Bucket, job db.Job) error {
	if err := s.EnsureLayout(ctx); err != nil {
		return step("layout", err)
	}
	low, err := s.lowDisk(ctx)
	if err != nil {
		return step("disk check", err)
	}
	if low {
		return step("disk check", errLowDisk)
	}
	row, _, err = s.converge(ctx, row)
	if err != nil {
		return err
	}
	changed, err := s.transition(ctx, row.ID, str(string(contracts.CrateCreating), string(contracts.CrateError)), contracts.CrateReady, "")
	if err != nil {
		return step("status", err)
	}
	if !changed {
		s.log().Info("crate_create: the status changed while creating, leaving it", "crate_id", row.ID)
		return nil
	}
	if err := s.SyncRoute(ctx); err != nil {
		return step("route", err)
	}
	return step("audit", s.audit(ctx, job, row, "crate.created", map[string]string{"quota_mb": fmt.Sprint(row.QuotaMb)}))
}

// converge makes Garage match a crate's row: the bucket (recreated, empty, if it is
// gone), its quotas, the browse key (sealed first, then imported) with read and write,
// and the CORS rule. Create and reconcile both use it. It returns the row (with the
// sealed key it may have stored) and the Garage bucket.
func (s *Service) converge(ctx context.Context, row db.Bucket) (db.Bucket, garage.Bucket, error) {
	gb, err := s.ensureBucket(ctx, row)
	if err != nil {
		return row, gb, step("bucket", err)
	}
	if err := s.applyQuotas(ctx, row, gb); err != nil {
		return row, gb, step("quota", err)
	}
	row, key, err := s.ensureBrowseKey(ctx, row)
	if err != nil {
		return row, gb, step("browse key", err)
	}
	// The browse key needs read and write on the bucket; never owner except below.
	if err := s.Garage.AllowBucketKey(ctx, gb.ID, row.GarageKeyID.String, garage.Permissions{Read: true, Write: true}); err != nil {
		return row, gb, step("browse key access", err)
	}
	if err := s.applyCORS(ctx, row, gb.ID, key); err != nil {
		return row, gb, step("cors", err)
	}
	return row, gb, nil
}

// ensureBucket finds the Garage bucket by the row's global alias or creates it.
func (s *Service) ensureBucket(ctx context.Context, row db.Bucket) (garage.Bucket, error) {
	alias := row.S3Name.String
	if alias == "" {
		return garage.Bucket{}, queue.Permanent(errors.New("the crate row has no bucket name"))
	}
	gb, err := s.Garage.GetBucketByAlias(ctx, alias)
	if err == nil {
		return gb, nil
	}
	if !garage.IsNotFound(err) {
		return gb, err
	}
	gb, err = s.Garage.CreateBucket(ctx, alias)
	if garage.IsConflict(err) { // made by a parallel attempt
		return s.Garage.GetBucketByAlias(ctx, alias)
	}
	return gb, err
}

// applyQuotas sets maxSize and maxObjects when Garage's differ from the row's.
// Garage's quota is approximate; this is the real (soft) limit, not a hard cap.
func (s *Service) applyQuotas(ctx context.Context, row db.Bucket, gb garage.Bucket) error {
	size, objs := quotaBytes(row), maxObjects(row)
	if gb.MaxSize != nil && *gb.MaxSize == size && gb.MaxObjects != nil && *gb.MaxObjects == objs {
		return nil
	}
	return s.Garage.SetQuotas(ctx, gb.ID, &size, &objs)
}

// ensureBrowseKey seals (once) and imports the crate's browse key.
func (s *Service) ensureBrowseKey(ctx context.Context, row db.Bucket) (db.Bucket, keyRef, error) {
	cur := keyRef{GarageID: row.GarageKeyID.String, Sealed: row.SealedBrowseSecret, KeyID: row.KeyID.String}
	reseal := func(ctx context.Context, expected string, next keyRef) (keyRef, bool, error) {
		got, err := s.Store.SealBucketBrowseKey(ctx, db.SealBucketBrowseKeyParams{
			ID: row.ID, SealedBrowseSecret: next.Sealed, KeyID: text(next.KeyID), GarageKeyID: text(next.GarageID), Expected: text(expected),
		})
		if errors.Is(err, pgx.ErrNoRows) { // another attempt (or a status change) won: use the row as it is
			got, err = s.Store.GetBucket(ctx, row.ID)
			if err != nil {
				return keyRef{}, false, err
			}
			row = got
			return keyRef{GarageID: got.GarageKeyID.String, Sealed: got.SealedBrowseSecret, KeyID: got.KeyID.String}, false, nil
		}
		if err != nil {
			return keyRef{}, false, err
		}
		row = got
		return keyRef{GarageID: got.GarageKeyID.String, Sealed: got.SealedBrowseSecret, KeyID: got.KeyID.String}, true, nil
	}
	ref, _, err := s.provisionKey(ctx, s.browseKeyName(row.S3Name.String), cur, reseal)
	if err != nil {
		return row, ref, err
	}
	return row, ref, nil
}

// applyCORS sets the bucket's CORS rule to the panel's origin. Garage allows this only
// to the bucket's owner, so the browse key is made owner for the call and the owner
// permission is removed again, whatever the call did (CORS persists
// after owner is removed and the key keeps read and write).
func (s *Service) applyCORS(ctx context.Context, row db.Bucket, bucketID string, key keyRef) (err error) {
	keyID := row.GarageKeyID.String
	if len(s.CORSOrigins) == 0 {
		// No panel origin to allow: nothing to set. Make sure no owner right is left over.
		return s.dropOwner(ctx, bucketID, keyID)
	}
	if err := s.Garage.AllowBucketKey(ctx, bucketID, keyID, garage.Permissions{Owner: true}); err != nil {
		return err
	}
	defer func() {
		if derr := s.dropOwner(context.WithoutCancel(ctx), bucketID, keyID); derr != nil && err == nil {
			err = derr
		}
	}()
	secret, oerr := s.Sealer.OpenSealed(key.Sealed, key.KeyID)
	if oerr != nil {
		return errors.New("open the browse key")
	}
	h, err := s.S3.Open(keyID, secret)
	if err != nil {
		return err
	}
	return h.SetCORS(ctx, row.S3Name.String, s.CORSOrigins)
}

func (s *Service) dropOwner(ctx context.Context, bucketID, keyID string) error {
	err := s.Garage.DenyBucketKey(ctx, bucketID, keyID, garage.Permissions{Owner: true})
	if garage.IsNotFound(err) {
		return nil
	}
	return err
}

// SyncRoute writes s3.yml while at least one crate is ready and removes it when none is.
func (s *Service) SyncRoute(ctx context.Context) error {
	if s.Routes == nil {
		return nil
	}
	n, err := s.Store.CountReadyBuckets(ctx)
	if err != nil {
		return fmt.Errorf("count ready crates: %w", err)
	}
	if n == 0 {
		return s.Routes.Remove(ctx)
	}
	base, err := s.Store.GetPlatformBaseDomain(ctx)
	if err != nil {
		return fmt.Errorf("read the platform domain: %w", err)
	}
	return s.Routes.Write(ctx, base)
}
