package cfaccount

import (
	"context"
	"errors"
	"fmt"

	"github.com/ashis05/modulo/agent/internal/cloudflare"
	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/contracts"
	"github.com/google/uuid"
)

// Disconnect is the cf_disconnect job. It removes everything Modulo made for
// the account, in an order that stops traffic first and can be retried at any
// point:
//
//  1. the account becomes 'disconnecting' (it can never go back);
//  2. each domain: marked removing and its route file rewritten, its DNS
//     record deleted at Cloudflare, then its row deleted;
//  3. the connector container is removed;
//  4. the tunnel is deleted at Cloudflare;
//  5. the account row is deleted.
//
// A token that no longer works (revoked, expired, or sealed with a lost key)
// does not trap the account: the Modulo side is still cleaned up completely
// and the audit entry says what was left behind at Cloudflare.
func (s *Service) Disconnect(ctx context.Context, job db.Job) error {
	a, ok, err := s.loadAccount(ctx, job.Payload)
	if err != nil {
		return err
	}
	if !ok {
		return nil // already gone
	}
	if a.Status != string(contracts.CfDisconnecting) {
		if _, err := s.Q.SetCfAccountStatus(ctx, db.SetCfAccountStatusParams{ID: a.ID, Status: string(contracts.CfDisconnecting)}); err != nil {
			return fmt.Errorf("mark the account disconnecting: %w", err)
		}
	}
	api, err := s.token(ctx, a.ID)
	leftBehind := err != nil
	if leftBehind && !tokenUnusable(err) {
		return err // a database or network problem, not a dead token: retry
	}
	if leftBehind {
		s.log().Warn("cloudflare account token cannot be used; cleaning up only what Modulo holds", "account_id", a.ID)
	}

	ds, err := s.Q.ListDomainsForCfAccount(ctx, uuid.NullUUID{UUID: a.ID, Valid: true})
	if err != nil {
		return fmt.Errorf("list the account's domains: %w", err)
	}
	for _, d := range ds {
		if err := s.Domains.BeginRemove(ctx, d); err != nil {
			return err
		}
		if !leftBehind {
			switch err := s.removeRecord(ctx, api, d); {
			case errors.Is(err, cloudflare.ErrUnauthorized):
				leftBehind = true
			case err != nil:
				return err
			}
		}
		if err := s.Domains.FinishRemove(ctx, d, job.RequestedBy); err != nil {
			return err
		}
	}

	if s.Docker != nil {
		if err := s.Docker.RemoveConnector(ctx, ConnectorName(a.ID)); err != nil {
			return fmt.Errorf("remove the connector: %w", err)
		}
	}
	if !leftBehind && a.TunnelID.Valid {
		switch err := api.DeleteTunnel(ctx, a.AccountID, a.TunnelID.String); {
		case errors.Is(err, cloudflare.ErrUnauthorized):
			leftBehind = true
		case err != nil && !errors.Is(err, cloudflare.ErrNotFound):
			return fmt.Errorf("delete the tunnel: %w", err)
		}
	}

	extra := map[string]string{}
	if leftBehind {
		extra["left_behind"] = "true"
		extra["note"] = "the token no longer works; DNS records and the tunnel may remain in the Cloudflare account"
	}
	s.auditAccount(ctx, a, job.RequestedBy, "cf.disconnected", extra)
	if _, err := s.Q.DeleteCfAccount(ctx, a.ID); err != nil {
		return fmt.Errorf("delete the account row: %w", err)
	}
	return nil
}
