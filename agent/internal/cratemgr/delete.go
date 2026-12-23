package cratemgr

import (
	"context"
	"errors"
	"fmt"

	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/agent/internal/garage"
	"github.com/ashis05/modulo/agent/internal/queue"
	"github.com/ashis05/modulo/contracts"
)

// HandleDelete is the crate_delete job. The panel has already set the crate to
// 'deleting' (typed name, owner). Order, each step safe to repeat:
//
//  1. every link's keys are deleted (so no app can write during the purge) and the
//     links marked revoking
//  2. every object is deleted with the browse key, then the Garage bucket (Garage
//     refuses a non-empty bucket, which is the safety net: a crate is never half deleted
//     with objects hidden; a bucket holding only unfinished multipart parts can go)
//  3. the browse key, then the row (its links cascade), then s3.yml if it was the last
//
// A failure leaves 'deleting' and the reconcile retries. There is no backup and no
// grace period.
func (s *Service) HandleDelete(ctx context.Context, job db.Job) error {
	ctx, row, unlock, err := s.loadCrate(ctx, job, "crate_delete")
	if err != nil || unlock == nil {
		return err
	}
	defer unlock()
	if err := s.authorize(ctx, job, row.ProjectID, "crate.delete"); err != nil {
		return err
	}
	if row.Status != string(contracts.CrateDeleting) {
		return queue.Permanent(fmt.Errorf("the crate is %s: it must be marked deleting first", row.Status))
	}
	if err := s.purge(ctx, row); err != nil {
		s.logFail("crate_delete", row.ID.String(), err)
		return err
	}
	return step("audit", s.audit(ctx, job, row, "crate.deleted", nil))
}

// purge does the whole deletion of a 'deleting' crate. The caller holds the crate's lock.
func (s *Service) purge(ctx context.Context, row db.Bucket) error {
	links, err := s.Store.ListBucketLinksForBucket(ctx, row.ID)
	if err != nil {
		return step("list links", err)
	}
	for _, l := range links {
		if l.Status != string(contracts.CrateLinkRevoking) {
			_, _ = s.Store.TransitionBucketLinkStatus(ctx, db.TransitionBucketLinkStatusParams{
				ID: l.ID, ToStatus: string(contracts.CrateLinkRevoking),
				FromStatuses: str(string(contracts.CrateLinkPending), string(contracts.CrateLinkReady), string(contracts.CrateLinkFailed)),
			})
		}
		for _, id := range []string{l.GarageKeyID.String, l.RetiringKeyID.String} {
			if id == "" {
				continue
			}
			if err := s.Garage.DeleteKey(ctx, id); err != nil && !garage.IsNotFound(err) {
				return step("revoke link keys", err)
			}
		}
	}

	alias := row.S3Name.String
	gb, err := s.Garage.GetBucketByAlias(ctx, alias)
	switch {
	case err == nil:
		if gb.Objects > 0 {
			if err := s.emptyBucket(ctx, row, gb); err != nil {
				return step("empty the bucket", err)
			}
		}
		if err := s.Garage.DeleteBucket(ctx, gb.ID); err != nil && !garage.IsNotFound(err) {
			return step("delete the bucket", err)
		}
	case garage.IsNotFound(err):
		// Already gone from Garage (a wiped volume, or a repeat).
	default:
		return step("find the bucket", err)
	}
	for _, id := range []string{row.GarageKeyID.String} {
		if id == "" {
			continue
		}
		if err := s.Garage.DeleteKey(ctx, id); err != nil && !garage.IsNotFound(err) {
			return step("delete the browse key", err)
		}
	}
	if _, err := s.Store.DeleteBucketRow(ctx, row.ID); err != nil {
		return step("delete the row", err)
	}
	return step("route", s.SyncRoute(ctx))
}

// emptyBucket deletes every object with the crate's browse key (made again from the
// sealed row if it is missing from Garage). Without a sealed key nothing could have
// been uploaded, so a non-empty bucket is an error.
func (s *Service) emptyBucket(ctx context.Context, row db.Bucket, gb garage.Bucket) error {
	if len(row.SealedBrowseSecret) == 0 {
		return errors.New("objects exist but the crate has no browse key")
	}
	row, key, err := s.ensureBrowseKey(ctx, row)
	if err != nil {
		return err
	}
	if err := s.Garage.AllowBucketKey(ctx, gb.ID, row.GarageKeyID.String, garage.Permissions{Read: true, Write: true}); err != nil {
		return err
	}
	secret, err := s.Sealer.OpenSealed(key.Sealed, key.KeyID)
	if err != nil {
		return errors.New("open the browse key")
	}
	h, err := s.S3.Open(row.GarageKeyID.String, secret)
	if err != nil {
		return err
	}
	if _, err := h.EmptyBucket(ctx, row.S3Name.String); err != nil {
		return err
	}
	return nil
}
