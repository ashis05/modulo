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

// linkPerms is what an app's key may do on its one bucket. Never owner.
var linkPerms = garage.Permissions{Read: true, Write: true}

// HandleLink is the crate_link job: make and seal the link's own key, allow it on this
// bucket only (read and write, never owner), and mark the link ready. The app picks the
// variables up on its next deploy.
func (s *Service) HandleLink(ctx context.Context, job db.Job) error {
	ctx, link, row, unlock, err := s.loadLink(ctx, job, "crate_link")
	if err != nil || unlock == nil {
		return err
	}
	defer unlock()
	switch link.Status {
	case string(contracts.CrateLinkPending), string(contracts.CrateLinkFailed), string(contracts.CrateLinkReady):
	default:
		s.log().Info("crate_link: nothing to do", "link_id", link.ID, "status", link.Status)
		return nil
	}
	// Always a requester with the right role; a job without one fails closed.
	if err := s.authorize(ctx, job, row.ProjectID, "crate.link"); err != nil {
		return err
	}
	switch row.Status {
	case string(contracts.CrateReady):
	case string(contracts.CrateCreating):
		// A new modulo.yml crate: its create job is still running. Try again shortly.
		return errors.New("the crate is not ready yet")
	default:
		_, _ = s.Store.TransitionBucketLinkStatus(context.WithoutCancel(ctx), db.TransitionBucketLinkStatusParams{
			ID: link.ID, FromStatuses: str(string(contracts.CrateLinkPending), string(contracts.CrateLinkFailed)), ToStatus: string(contracts.CrateLinkFailed),
		})
		return queue.Permanent(fmt.Errorf("the crate is %s: it cannot be linked", row.Status))
	}

	if err := s.linkKey(ctx, link, row); err != nil {
		if ctx.Err() == nil {
			_, _ = s.Store.TransitionBucketLinkStatus(context.WithoutCancel(ctx), db.TransitionBucketLinkStatusParams{
				ID: link.ID, FromStatuses: str(string(contracts.CrateLinkPending)), ToStatus: string(contracts.CrateLinkFailed),
			})
		}
		s.logFail("crate_link", link.ID.String(), err)
		return err
	}
	n, err := s.Store.TransitionBucketLinkStatus(ctx, db.TransitionBucketLinkStatusParams{
		ID: link.ID, FromStatuses: str(string(contracts.CrateLinkPending), string(contracts.CrateLinkFailed)), ToStatus: string(contracts.CrateLinkReady),
	})
	if err != nil {
		return step("status", err)
	}
	if n == 0 {
		return nil // already ready (a repeated job)
	}
	return step("audit", s.audit(ctx, job, row, "crate.linked", map[string]string{"app_id": link.AppID.String(), "env_prefix": link.EnvPrefix}))
}

// linkKey makes sure the link's key exists in Garage (sealed first) with read and
// write on this bucket only.
func (s *Service) linkKey(ctx context.Context, link db.BucketLink, row db.Bucket) error {
	gb, err := s.Garage.GetBucketByAlias(ctx, row.S3Name.String)
	if err != nil {
		return step("bucket", err)
	}
	link, _, err = s.ensureLinkKey(ctx, link)
	if err != nil {
		return step("key", err)
	}
	if err := s.Garage.AllowBucketKey(ctx, gb.ID, link.GarageKeyID.String, linkPerms); err != nil {
		return step("key access", err)
	}
	return nil
}

// ensureLinkKey seals (once) and imports a link's key.
func (s *Service) ensureLinkKey(ctx context.Context, link db.BucketLink) (db.BucketLink, keyRef, error) {
	cur := keyRef{GarageID: link.GarageKeyID.String, Sealed: link.SealedSecret, KeyID: link.KeyID.String}
	reseal := func(ctx context.Context, expected string, next keyRef) (keyRef, bool, error) {
		got, err := s.Store.SealBucketLinkKey(ctx, db.SealBucketLinkKeyParams{
			ID: link.ID, SealedSecret: next.Sealed, KeyID: text(next.KeyID), GarageKeyID: text(next.GarageID), Expected: text(expected),
		})
		won := true
		if errors.Is(err, pgx.ErrNoRows) {
			won = false
			got, err = s.Store.GetBucketLink(ctx, link.ID)
		}
		if err != nil {
			return keyRef{}, false, err
		}
		link = got
		return keyRef{GarageID: got.GarageKeyID.String, Sealed: got.SealedSecret, KeyID: got.KeyID.String}, won, nil
	}
	ref, _, err := s.provisionKey(ctx, s.linkKeyName(link.ID), cur, reseal)
	return link, ref, err
}

// HandleUnlink is the crate_unlink job: the Garage key is deleted (the app loses access
// at once, even while its container still runs) and then the row goes. The deploy overlay
// already skips a revoking link, so the next deploy has no keys.
func (s *Service) HandleUnlink(ctx context.Context, job db.Job) error {
	ctx, link, row, unlock, err := s.loadLink(ctx, job, "crate_unlink")
	if err != nil || unlock == nil {
		return err
	}
	defer unlock()
	if err := s.authorize(ctx, job, row.ProjectID, "crate.link"); err != nil {
		return err
	}
	if link.Status != string(contracts.CrateLinkRevoking) {
		if _, err := s.Store.TransitionBucketLinkStatus(ctx, db.TransitionBucketLinkStatusParams{
			ID: link.ID, ToStatus: string(contracts.CrateLinkRevoking),
			FromStatuses: str(string(contracts.CrateLinkPending), string(contracts.CrateLinkReady), string(contracts.CrateLinkFailed)),
		}); err != nil {
			return step("status", err)
		}
	}
	if err := s.revokeLink(ctx, link); err != nil {
		s.logFail("crate_unlink", link.ID.String(), err)
		return err
	}
	return step("audit", s.audit(ctx, job, row, "crate.unlinked", map[string]string{"app_id": link.AppID.String(), "env_prefix": link.EnvPrefix}))
}

// revokeLink deletes a link's keys (current and retiring) and then its row. A key that
// is already gone is fine.
func (s *Service) revokeLink(ctx context.Context, link db.BucketLink) error {
	for _, id := range []string{link.GarageKeyID.String, link.RetiringKeyID.String} {
		if id == "" {
			continue
		}
		if err := s.Garage.DeleteKey(ctx, id); err != nil && !garage.IsNotFound(err) {
			return step("revoke key", err)
		}
	}
	if _, err := s.Store.DeleteBucketLinkRow(ctx, link.ID); err != nil {
		return step("delete link", err)
	}
	return nil
}

// HandleRotate is the crate_rotate job: a new key for the link (sealed, imported,
// allowed), the old key parked in retiring_key_id, and a redeploy of the app. The old
// key is deleted once that deployment is live, or after RetireAfter, so a rotation
// never causes an outage. A retry after a crash continues instead of rotating again.
func (s *Service) HandleRotate(ctx context.Context, job db.Job) error {
	ctx, link, row, unlock, err := s.loadLink(ctx, job, "crate_rotate")
	if err != nil || unlock == nil {
		return err
	}
	defer unlock()
	if err := s.authorize(ctx, job, row.ProjectID, "crate.rotate"); err != nil {
		return err
	}
	if link.Status != string(contracts.CrateLinkReady) || row.Status != string(contracts.CrateReady) {
		return queue.Permanent(fmt.Errorf("the link is %s and the crate %s: only a ready link can be rotated", link.Status, row.Status))
	}

	// Did this job (or an earlier attempt of it) already swap the key? Then carry on.
	swapped := link.RetiringKeyID.Valid && link.RotatedAt != nil && !link.RotatedAt.Before(job.CreatedAt)
	if !swapped {
		if link.RetiringKeyID.Valid {
			// An older rotation is still waiting for its old key to go: retire it now.
			if err := s.retireKey(ctx, link.ID, link.RetiringKeyID.String); err != nil {
				return step("retire old key", err)
			}
		}
		link, err = s.swapKey(ctx, link)
		if err != nil {
			return step("new key", err)
		}
	}
	gb, err := s.Garage.GetBucketByAlias(ctx, row.S3Name.String)
	if err != nil {
		return step("bucket", err)
	}
	link, _, err = s.ensureLinkKey(ctx, link)
	if err != nil {
		return step("key", err)
	}
	if err := s.Garage.AllowBucketKey(ctx, gb.ID, link.GarageKeyID.String, linkPerms); err != nil {
		return step("key access", err)
	}
	if err := s.redeploy(ctx, link, job); err != nil {
		return step("redeploy", err)
	}
	return step("audit", s.audit(ctx, job, row, "crate.rotated", map[string]string{"app_id": link.AppID.String(), "env_prefix": link.EnvPrefix}))
}

// swapKey stores a fresh sealed key in the link and parks the old id, in one statement.
// The new key is imported by the caller right after.
func (s *Service) swapKey(ctx context.Context, link db.BucketLink) (db.BucketLink, error) {
	id, secret, err := newKey()
	if err != nil {
		return link, err
	}
	sealed, keyID, err := s.Sealer.SealOwn([]byte(secret))
	if err != nil {
		return link, fmt.Errorf("seal key: %w", err)
	}
	got, err := s.Store.RotateBucketLinkKey(ctx, db.RotateBucketLinkKeyParams{
		ID: link.ID, SealedSecret: sealed, KeyID: text(keyID), GarageKeyID: text(id),
		RetiringKeyID: link.GarageKeyID, Expected: link.GarageKeyID.String,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return link, errors.New("the link changed while rotating")
	}
	if err != nil {
		return link, err
	}
	return got, nil
}

func (s *Service) redeploy(ctx context.Context, link db.BucketLink, job db.Job) error {
	if s.Redeployer == nil {
		return nil
	}
	targets, err := s.Redeployer.RedeployTargets(ctx, link.ID)
	if err != nil {
		return fmt.Errorf("list linked app: %w", err)
	}
	for _, t := range targets {
		if err := s.Redeployer.QueueRedeploy(ctx, t, job.RequestedBy.UUID); err != nil {
			return fmt.Errorf("queue redeploy: %w", err)
		}
	}
	return nil
}

// logFail logs a failure by code or step, never the text of a Garage answer.
func (s *Service) logFail(job, id string, err error) {
	if c := Code(err); c != "" {
		s.log().Error(job+" failed", "id", id, "code", c)
		return
	}
	s.log().Error(job+" failed", "id", id, "err", err)
}
