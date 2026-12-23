package domains

import (
	"context"
	"errors"
	"fmt"

	"github.com/ashis05/modulo/agent/internal/cloudflare"
	"github.com/ashis05/modulo/agent/internal/config"
	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/agent/internal/queue"
	"github.com/ashis05/modulo/contracts"
	"github.com/google/uuid"
)

// Remove is the domain_remove job. Order matters: the row becomes 'removing'
// (the name stays reserved), the route file is rewritten without it, then
// Cloudflare is cleaned up, and only then the row and the name go. Any step
// can fail and the job can run again: the row stays 'removing' and reconcile
// queues the job again.
func (s *Service) Remove(ctx context.Context, job db.Job) error {
	d, ok, err := s.loadDomain(ctx, job.Payload)
	if err != nil {
		return queue.Permanent(err)
	}
	if !ok {
		return nil // already gone
	}
	if d.Status != string(contracts.DomainRemoving) {
		if _, err := s.Q.SetDomainStatus(ctx, db.SetDomainStatusParams{ID: d.ID, Status: string(contracts.DomainRemoving)}); err != nil {
			return fmt.Errorf("mark domain removing: %w", err)
		}
		d.Status = string(contracts.DomainRemoving)
	}
	// The route goes first, so traffic stops before Cloudflare is touched.
	if err := s.Sync(ctx, d.AppID); err != nil {
		return err
	}
	return s.deleteDomain(ctx, d, job.RequestedBy)
}

// deleteDomain removes what a domain created at Cloudflare, then its row.
func (s *Service) deleteDomain(ctx context.Context, d db.Domain, actor uuid.NullUUID) error {
	if d.Mode == string(contracts.DomainModeAccount) {
		if s.Account == nil {
			return errors.New("cannot remove a Cloudflare account domain: account domains are not available")
		}
		if err := s.Account.Remove(ctx, d); err != nil {
			return fmt.Errorf("remove account domain: %w", err)
		}
	} else if err := s.removeHostname(ctx, d); err != nil {
		return err
	}
	s.audit(ctx, d, actor, "domain.removed", nil)
	if _, err := s.Q.DeleteDomain(ctx, d.ID); err != nil {
		return fmt.Errorf("delete domain row: %w", err)
	}
	return nil
}

// removeHostname deletes a Mode 1 custom hostname at Cloudflare. A hostname
// that was never created needs no Cloudflare call, so a domain that never got
// past the form can be removed with no token. If there is no saved id but
// Cloudflare is configured, it looks the name up, because the agent may have
// crashed after creating it and before saving its id.
func (s *Service) removeHostname(ctx context.Context, d db.Domain) error {
	hasID := d.CfHostnameID.Valid && d.CfHostnameID.String != ""
	api, err := s.api()
	if err != nil {
		if !errors.Is(err, config.ErrCloudflareNotConfigured) {
			return fmt.Errorf("get the Cloudflare client: %w", err)
		}
		if !hasID {
			return nil
		}
		// Keep the row: dropping it would orphan a hostname that counts against the cap.
		return queue.Permanent(fmt.Errorf("%s: cannot remove %s from Cloudflare", NotConfiguredMessage, d.Hostname))
	}
	id := d.CfHostnameID.String
	if !hasID {
		h, found, err := s.findHostname(ctx, api, d.Hostname)
		if err != nil {
			return fmt.Errorf("look up the hostname at Cloudflare: %w", err)
		}
		if !found {
			return nil
		}
		id = h.ID
	}
	if err := api.DeleteCustomHostname(ctx, s.zone(d), id); err != nil && !errors.Is(err, cloudflare.ErrNotFound) {
		return fmt.Errorf("delete the hostname at Cloudflare: %w", err)
	}
	return nil
}

// RemoveAllForApp is the app-delete hook: it drops the app's custom-domain
// route, then removes every domain (Mode 1 and Mode 2) the way domain_remove
// does. If Cloudflare is down the error comes back, the delete_app job
// retries and the app stays 'deleting', instead of orphaning hostnames that
// count against the cap. With no token configured and a hostname that exists
// at Cloudflare it fails with a clear message and the app stays 'deleting'
// until the token is installed.
func (s *Service) RemoveAllForApp(ctx context.Context, appID uuid.UUID, appSlug string, actor uuid.NullUUID) error {
	unlock := s.lockApp(appID)
	err := s.Router.RemoveDomains(ctx, appSlug)
	unlock()
	if err != nil {
		return fmt.Errorf("remove domain route: %w", err)
	}
	ds, err := s.Q.ListDomainsForApp(ctx, appID)
	if err != nil {
		return fmt.Errorf("list domains: %w", err)
	}
	for _, d := range ds {
		if d.Status != string(contracts.DomainRemoving) {
			if _, err := s.Q.SetDomainStatus(ctx, db.SetDomainStatusParams{ID: d.ID, Status: string(contracts.DomainRemoving)}); err != nil {
				return fmt.Errorf("mark domain removing: %w", err)
			}
		}
		if err := s.deleteDomain(ctx, d, actor); err != nil {
			return fmt.Errorf("remove domain %s: %w", d.Hostname, err)
		}
	}
	return nil
}

// BeginRemove marks a domain removing (the name stays reserved) and rewrites
// its app's route file without it. Disconnecting a Cloudflare account uses it
// before it cleans up the account's side, then FinishRemove.
func (s *Service) BeginRemove(ctx context.Context, d db.Domain) error {
	if d.Status != string(contracts.DomainRemoving) {
		if _, err := s.Q.SetDomainStatus(ctx, db.SetDomainStatusParams{ID: d.ID, Status: string(contracts.DomainRemoving)}); err != nil {
			return fmt.Errorf("mark domain removing: %w", err)
		}
	}
	return s.Sync(ctx, d.AppID)
}

// FinishRemove audits the removal and deletes the row (the name is free again).
// The Cloudflare side must already be clean.
func (s *Service) FinishRemove(ctx context.Context, d db.Domain, actor uuid.NullUUID) error {
	s.audit(ctx, d, actor, "domain.removed", nil)
	if _, err := s.Q.DeleteDomain(ctx, d.ID); err != nil {
		return fmt.Errorf("delete domain row: %w", err)
	}
	return nil
}
