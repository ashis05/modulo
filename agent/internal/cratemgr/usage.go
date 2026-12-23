package cratemgr

import (
	"context"
	"errors"
	"fmt"

	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/agent/internal/garage"
	"github.com/ashis05/modulo/contracts"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
)

// ErrQuotaExceeded is the answer of UploadFits when an object would not fit. Its text
// is the fixed code; the quota is approximate, so this is a pre-check, not a hard cap.
var ErrQuotaExceeded error = &codeError{code: contracts.CrateErrQuotaExceeded}

// HandleUsage is the crate_usage job (a system job; the agent also runs it itself every
// UsageEvery). For each ready crate it reads Garage's size, adds the unfinished
// multipart bytes Garage does not count, stores them with the over-quota flag, and
// aborts multipart uploads older than UploadAbortAge. It also deletes rotated keys that
// are due. One failing crate does not stop the others.
func (s *Service) HandleUsage(ctx context.Context, _ db.Job) error {
	if !s.Configured() {
		return errNotConfigured
	}
	return s.UsagePass(ctx)
}

// UsagePass is one usage pass. Two passes never run at once in this process.
func (s *Service) UsagePass(ctx context.Context) error {
	if !s.passMu.TryLock() {
		return nil
	}
	defer s.passMu.Unlock()
	rows, err := s.Store.ListBucketsForReconcile(ctx)
	if err != nil {
		return fmt.Errorf("list crates: %w", err)
	}
	// Below the free-space floor every unfinished upload on the platform is aborted:
	// unfinished parts are not in any quota and the disk is shared with Postgres.
	low, lerr := s.lowDisk(ctx)
	if lerr != nil {
		s.logFail("crate_usage", "disk", lerr)
	}
	var errs []error
	for _, row := range rows {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if row.Status != string(contracts.CrateReady) {
			continue
		}
		if err := s.usageOne(ctx, row, low); err != nil {
			s.logFail("crate_usage", row.ID.String(), err)
			errs = append(errs, fmt.Errorf("crate %s: %w", row.ID, err))
		}
	}
	if err := s.retireDue(ctx); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

func (s *Service) usageOne(ctx context.Context, row db.Bucket, lowDisk bool) error {
	gb, err := s.Garage.GetBucketByAlias(ctx, row.S3Name.String)
	if garage.IsNotFound(err) {
		return nil // the reconcile recreates it
	}
	if err != nil {
		return err
	}
	// Garage counts only finished objects; parts nobody completed take disk and pass the
	// quota check at complete, so they count here.
	total := gb.Bytes + gb.UnfinishedMultipartUploadBytes
	// A crate whose stored + unfinished bytes reach the quota (a presigned PUT cannot
	// bind its length, so parts can pile up past it) loses all its unfinished uploads,
	// whatever their age; so does every crate while the disk is below the floor.
	abortAll := lowDisk || total >= quotaBytes(row)
	unfinished := gb.UnfinishedMultipartUploadBytes
	if gb.UnfinishedMultipartUploads > 0 {
		n, err := s.SweepUploads(ctx, row, abortAll)
		if err != nil {
			return fmt.Errorf("sweep uploads: %w", err)
		}
		if n > 0 {
			s.log().Info("aborted multipart uploads", "crate_id", row.ID, "count", n, "all", abortAll)
		}
		if abortAll {
			unfinished = 0 // all gone; do not wait for the next pass to say so
		}
	}
	if _, err := s.Store.SetBucketUsage(ctx, db.SetBucketUsageParams{
		ID:              row.ID,
		BytesUsed:       pgtype.Int8{Int64: gb.Bytes, Valid: true},
		ObjectsUsed:     pgtype.Int8{Int64: gb.Objects, Valid: true},
		UnfinishedBytes: pgtype.Int8{Int64: unfinished, Valid: true},
		OverQuota:       gb.Bytes+unfinished >= quotaBytes(row),
	}); err != nil {
		return fmt.Errorf("store usage: %w", err)
	}
	return nil
}

// SweepUploads aborts the crate's unfinished multipart uploads older than UploadAbortAge
// (2 hours in production), or all of them when all is true, with the browse key. Garage does not clean them up by itself
// (as far as is known), and a link key can park unbounded unfinished parts.
func (s *Service) SweepUploads(ctx context.Context, row db.Bucket, all bool) (int, error) {
	if len(row.SealedBrowseSecret) == 0 || !row.GarageKeyID.Valid {
		return 0, nil
	}
	secret, err := s.Sealer.OpenSealed(row.SealedBrowseSecret, row.KeyID.String)
	if err != nil {
		return 0, errors.New("open the browse key")
	}
	h, err := s.S3.Open(row.GarageKeyID.String, secret)
	if err != nil {
		return 0, err
	}
	ups, err := h.ListUploads(ctx, row.S3Name.String)
	if err != nil {
		return 0, err
	}
	cutoff := s.now().Add(-s.UploadAbortAge)
	n := 0
	for _, u := range ups {
		if !all && u.Initiated.After(cutoff) {
			continue
		}
		if err := h.AbortUpload(ctx, row.S3Name.String, u.Key, u.UploadID); err != nil && !garage.IsNotFound(err) {
			return n, err
		}
		n++
	}
	return n, nil
}

// UploadFits is the helper the browser's upload_begin calls before it starts an
// upload: it reads the crate's current size from Garage (stored plus unfinished parts)
// and returns ErrQuotaExceeded when size more bytes would pass the quota. The quota is
// approximate: concurrent uploads can overshoot it, so a nil answer is not a promise.
func (s *Service) UploadFits(ctx context.Context, crateID uuid.UUID, size int64) error {
	if !s.Configured() {
		return errNotConfigured
	}
	if err := s.CheckDisk(ctx); err != nil {
		return err
	}
	row, err := s.Store.GetBucket(ctx, crateID)
	if err != nil {
		return fmt.Errorf("load crate: %w", err)
	}
	if row.Status != string(contracts.CrateReady) {
		return &codeError{code: contracts.CrateErrNotReady}
	}
	gb, err := s.Garage.GetBucketByAlias(ctx, row.S3Name.String)
	if err != nil {
		return err
	}
	if !FitsQuota(row.QuotaMb, gb.Bytes, gb.UnfinishedMultipartUploadBytes, size) {
		return ErrQuotaExceeded
	}
	return nil
}

// PartAllowed is the cheap check before upload_part hands out part URLs. It refuses with
// low_disk when Garage's free space is below the floor (cached), and with quota_exceeded
// when the crate's last-known stored + unfinished bytes (the usage pass, every
// UsageEvery) already reach its quota. It does not call Garage per part for the quota.
func (s *Service) PartAllowed(ctx context.Context, crateID uuid.UUID) error {
	if !s.Configured() {
		return errNotConfigured
	}
	if err := s.CheckDisk(ctx); err != nil {
		return err
	}
	row, err := s.Store.GetBucket(ctx, crateID)
	if err != nil {
		return fmt.Errorf("load crate: %w", err)
	}
	if row.Status != string(contracts.CrateReady) {
		return &codeError{code: contracts.CrateErrNotReady}
	}
	if row.BytesUsed.Valid && row.UnfinishedBytes.Valid &&
		row.BytesUsed.Int64+row.UnfinishedBytes.Int64 >= quotaBytes(row) {
		return ErrQuotaExceeded
	}
	return nil
}

// retireDue deletes every rotated link's old key that is due: a deployment that started
// after the rotation is live (and its old container has had RetireGrace to stop), or the
// app has no live deployment at all, or RetireAfter passed.
func (s *Service) retireDue(ctx context.Context) error {
	rows, err := s.Store.ListRetiringBucketLinks(ctx)
	if err != nil {
		return fmt.Errorf("list retiring keys: %w", err)
	}
	now := s.now()
	var errs []error
	for _, r := range rows {
		due := r.RotatedAt == nil || !now.Before(r.RotatedAt.Add(s.RetireAfter)) || r.LiveAt == nil ||
			(r.LiveStartedAt != nil && !r.LiveStartedAt.Before(*r.RotatedAt) && !now.Before(r.LiveAt.Add(s.RetireGrace)))
		if !due {
			continue
		}
		if err := s.retireKey(ctx, r.ID, r.RetiringKeyID.String); err != nil {
			errs = append(errs, fmt.Errorf("retire key of link %s: %w", r.ID, err))
		}
	}
	return errors.Join(errs...)
}

// retireKey deletes an old key and clears the marker. A key already gone is fine.
func (s *Service) retireKey(ctx context.Context, linkID uuid.UUID, keyID string) error {
	if err := s.Garage.DeleteKey(ctx, keyID); err != nil && !garage.IsNotFound(err) {
		return err
	}
	_, err := s.Store.ClearBucketLinkRetiring(ctx, db.ClearBucketLinkRetiringParams{ID: linkID, RetiringKeyID: text(keyID)})
	return err
}
