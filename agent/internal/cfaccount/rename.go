package cfaccount

import (
	"context"
	"errors"
	"fmt"

	"github.com/ashis05/modulo/agent/internal/cloudflare"
	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/agent/internal/queue"
	"github.com/ashis05/modulo/contracts"
)

// RenameTunnel is the cf_tunnel_rename job, run once per connected
// account by a platform admin. It renames the tunnel Modulo made in the user's own
// Cloudflare account to TunnelName(project slug) with the stored token and records
// the new name. Only the name changes: the tunnel keeps its id, token, ingress and
// connections, so no traffic is interrupted and the connector is not touched.
//
// When the token cannot be used, or lacks the permission to edit the tunnel, or
// the tunnel is gone, or the new name is taken, the tunnel is LEFT as it is and the
// audit log gets "cf_tunnel.rename_pending" with the reason: that account is listed
// "pending the owner". The job then ends without an error, because retrying cannot help.
// A network or database problem is returned and retried.
func (s *Service) RenameTunnel(ctx context.Context, job db.Job) error {
	// The queue skips the platform-admin re-check for a job with no requester (the
	// agent's own schedule). This job is never scheduled: refuse it here.
	if !job.RequestedBy.Valid {
		return queue.Permanent(errors.New("cf_tunnel_rename needs a requester who is a platform admin"))
	}
	a, ok, err := s.loadAccount(ctx, job.Payload)
	if err != nil {
		return err
	}
	if !ok || !a.TunnelID.Valid || a.TunnelID.String == "" || a.Status == string(contracts.CfDisconnecting) {
		return nil // gone, never had a tunnel, or on its way out
	}
	slug, err := s.Q.GetProjectSlug(ctx, a.ProjectID)
	if err != nil {
		return fmt.Errorf("load project: %w", err)
	}
	want := TunnelName(slug)
	if a.TunnelName.Valid && a.TunnelName.String == want {
		return nil // already named
	}
	api, err := s.token(ctx, a.ID)
	if err != nil {
		if tokenUnusable(err) {
			return s.renamePending(ctx, job, a, "token_unusable")
		}
		return err
	}
	switch err := api.RenameTunnel(ctx, a.AccountID, a.TunnelID.String, want); {
	case err == nil:
	case errors.Is(err, cloudflare.ErrUnauthorized):
		return s.renamePending(ctx, job, a, "token_lacks_permission")
	case errors.Is(err, cloudflare.ErrNotFound):
		return s.renamePending(ctx, job, a, "tunnel_not_found")
	case errors.Is(err, cloudflare.ErrConflict):
		return s.renamePending(ctx, job, a, "name_taken")
	default:
		return fmt.Errorf("rename the tunnel: %w", err)
	}
	if _, err := s.Q.SetCfAccountTunnel(ctx, db.SetCfAccountTunnelParams{ID: a.ID, TunnelID: a.TunnelID.String, TunnelName: want}); err != nil {
		return fmt.Errorf("save the tunnel name: %w", err)
	}
	s.auditAccount(ctx, a, job.RequestedBy, "cf_tunnel.renamed", map[string]string{"tunnel": want})
	return nil
}

func (s *Service) renamePending(ctx context.Context, job db.Job, a db.GetCfAccountRow, reason string) error {
	s.log().Warn("cloudflare tunnel not renamed: pending a person", "account_id", a.ID, "reason", reason)
	s.auditAccount(ctx, a, job.RequestedBy, "cf_tunnel.rename_pending", map[string]string{"reason": reason})
	return nil
}
