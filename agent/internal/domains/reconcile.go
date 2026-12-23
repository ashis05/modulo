package domains

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/agent/internal/routes"
	"github.com/ashis05/modulo/contracts"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Reconcile makes the domain state match the database again. It is called by
// the hourly reconcile job and never fails the reconcile itself: it returns
// what went wrong so the caller can log it.
//
//  1. every app's dom file is rewritten from the database, and dom files with
//     no active domain are removed;
//  2. a pending domain with no waiting or running job gets one again, and so
//     does a removing domain;
//  3. Cloudflare custom hostnames with no row are logged (report only).
func (s *Service) Reconcile(ctx context.Context) error {
	var errs []error
	if err := s.reconcileRoutes(ctx); err != nil {
		errs = append(errs, err)
	}
	if err := s.reconcileJobs(ctx); err != nil {
		errs = append(errs, err)
	}
	if err := s.reportOrphans(ctx); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

func (s *Service) reconcileRoutes(ctx context.Context) error {
	rows, err := s.Q.ListDomainRoutes(ctx)
	if err != nil {
		return fmt.Errorf("list domain routes: %w", err)
	}
	type group struct {
		app      uuid.UUID
		hosts    []routes.Host
		redirect string
	}
	want := map[string]*group{}
	for _, r := range rows {
		g := want[r.AppSlug]
		if g == nil {
			g = &group{app: r.AppID}
			want[r.AppSlug] = g
		}
		g.hosts = append(g.hosts, hostOf(r.Hostname))
		if r.IsPrimary {
			g.redirect = redirectTarget(r.RedirectToPrimary, r.Hostname)
		}
	}
	var errs []error
	for slug, g := range want {
		unlock := s.lockApp(g.app)
		err := s.Router.WriteDomainRoutes(ctx, slug, g.hosts, g.redirect)
		unlock()
		if err != nil {
			errs = append(errs, fmt.Errorf("write domain route for %s: %w", slug, err))
		}
	}
	files, err := s.Router.ListDomainFiles(ctx)
	if err != nil {
		return errors.Join(append(errs, fmt.Errorf("list domain route files: %w", err))...)
	}
	for _, slug := range files {
		if _, ok := want[slug]; ok {
			continue
		}
		if err := s.Router.RemoveDomains(ctx, slug); err != nil {
			errs = append(errs, fmt.Errorf("remove stale domain route %s: %w", slug, err))
			continue
		}
		s.log().Info("reconcile: removed a domain route with no active domain", "app", slug)
	}
	return errors.Join(errs...)
}

func (s *Service) reconcileJobs(ctx context.Context) error {
	open, err := s.Q.ListOpenDomains(ctx)
	if err != nil {
		return fmt.Errorf("list open domains: %w", err)
	}
	var errs []error
	for _, d := range open {
		if d.Mode != string(contracts.DomainModeSaas) {
			continue // Mode 2 jobs belong to the connected-account code
		}
		var typ contracts.JobType
		switch {
		case d.Status == string(contracts.DomainRemoving):
			typ = contracts.JobDomainRemove
		case d.CfHostnameID.Valid && d.CfHostnameID.String != "":
			typ = contracts.JobDomainVerify
		default:
			typ = contracts.JobDomainAdd // the add job was lost before it saved the hostname
		}
		payload, _ := json.Marshal(contracts.DomainPayload{DomainID: d.ID.String()})
		_, err := s.Q.InsertDomainJobIfNoneOpen(ctx, db.InsertDomainJobIfNoneOpenParams{
			Type: string(typ), Payload: payload, ProjectID: d.ProjectID,
		})
		switch {
		case errors.Is(err, pgx.ErrNoRows):
		case err != nil:
			errs = append(errs, fmt.Errorf("re-queue %s: %w", typ, err))
		default:
			s.log().Info("reconcile: re-queued a lost domain job", "type", string(typ), "domain_id", d.ID)
		}
	}
	return errors.Join(errs...)
}

// reportOrphans logs Cloudflare hostnames no row knows about. It deletes nothing.
func (s *Service) reportOrphans(ctx context.Context) error {
	api, err := s.api()
	if err != nil {
		return nil // no token: nothing to compare
	}
	all, err := api.ListCustomHostnames(ctx, s.ZoneID)
	if err != nil {
		return fmt.Errorf("list Cloudflare hostnames: %w", err)
	}
	ids, err := s.Q.ListCfHostnameIDs(ctx)
	if err != nil {
		return fmt.Errorf("list known hostname ids: %w", err)
	}
	known := make(map[string]bool, len(ids))
	for _, id := range ids {
		known[id] = true
	}
	for _, h := range all {
		if !known[h.ID] {
			s.log().Warn("reconcile: a Cloudflare custom hostname has no domain row (it still counts against the cap)", "hostname", h.Hostname, "cf_id", h.ID)
		}
	}
	return nil
}
