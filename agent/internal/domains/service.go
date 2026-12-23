// Package domains is the agent's custom-domain jobs:
// domain_add, domain_verify (a self-requeueing poll) and domain_remove,
// the dom-<slug>.yml route sync, the reconcile repair and the app-delete
// cleanup. Mode 1 (Cloudflare for SaaS) lives here; Mode 2 (a connected
// Cloudflare account) plugs in through AccountDomains.
//
// Rules that shape the code: routes come only from the database and only for
// active domains; a removed domain drops its route before anything is
// deleted at Cloudflare; no job ever logs a token (the Cloudflare client wraps
// its errors); every job is safe to run twice.
package domains

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/ashis05/modulo/agent/internal/cloudflare"
	"github.com/ashis05/modulo/agent/internal/config"
	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/agent/internal/routes"
	"github.com/ashis05/modulo/contracts"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

// SaasLimit is the Mode 1 cap: 50 hostnames, inside the free 100.
const SaasLimit = 50

// NotConfiguredMessage is what a domain says when the platform token is missing.
const NotConfiguredMessage = "Cloudflare is not configured on this server (no API token installed). Ask the platform admin. Existing apps and their routes are not affected."

// AccountDomains is Mode 2. While it is nil, a Mode 2 domain can't
// be added or removed by this package, so app delete refuses to drop one.
type AccountDomains interface {
	// Add creates the DNS record and ingress rule for a Mode 2 domain and
	// marks it active (or failed). It must be safe to run twice.
	Add(ctx context.Context, job db.Job, d db.Domain) error
	// Remove deletes the DNS record and ingress rule. Missing ones are success.
	// It does not delete the row; the caller does.
	Remove(ctx context.Context, d db.Domain) error
}

// Service holds what the domain jobs share.
type Service struct {
	Q      *db.Queries
	Router routes.DomainRouter
	// API returns the platform Cloudflare client, or config.ErrCloudflareNotConfigured.
	API func() (cloudflare.API, error)
	// ZoneID is CF_ZONE_ID, the zone custom hostnames are created in.
	ZoneID string
	// BaseDomain is APP_DOMAIN; hostnames under it are refused.
	BaseDomain string
	// Limit is the Mode 1 cap; zero means SaasLimit.
	Limit   int
	Account AccountDomains
	Now     func() time.Time
	Log     *slog.Logger

	locks sync.Map // app id -> *sync.Mutex, one dom file write at a time per app
}

func (s *Service) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *Service) log() *slog.Logger {
	if s.Log != nil {
		return s.Log
	}
	return slog.Default()
}

func (s *Service) limit() int {
	if s.Limit > 0 {
		return s.Limit
	}
	return SaasLimit
}

func (s *Service) api() (cloudflare.API, error) {
	if s.API == nil {
		return nil, config.ErrCloudflareNotConfigured
	}
	return s.API()
}

func (s *Service) zone(d db.Domain) string {
	if d.CfZoneID.Valid && d.CfZoneID.String != "" {
		return d.CfZoneID.String
	}
	return s.ZoneID
}

func (s *Service) lockApp(id uuid.UUID) func() {
	v, _ := s.locks.LoadOrStore(id, &sync.Mutex{})
	m := v.(*sync.Mutex)
	m.Lock()
	return m.Unlock
}

// message turns an error into text for domains.error. The Cloudflare client
// never puts a token or URL in an error, so this is only trimmed.
func message(err error) string {
	m := strings.TrimSpace(err.Error())
	if len(m) > 300 {
		m = m[:300] + "..."
	}
	return m
}

func text(s string) pgtype.Text { return pgtype.Text{String: s, Valid: s != ""} }

// loadDomain returns the domain, or (zero, false, nil) when it is gone.
func (s *Service) loadDomain(ctx context.Context, payload []byte) (db.Domain, bool, error) {
	var p contracts.DomainPayload
	if err := json.Unmarshal(payload, &p); err != nil {
		return db.Domain{}, false, fmt.Errorf("bad domain payload: %w", err)
	}
	id, err := uuid.Parse(p.DomainID)
	if err != nil {
		return db.Domain{}, false, fmt.Errorf("bad domain id in payload: %w", err)
	}
	d, err := s.Q.GetDomain(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return db.Domain{}, false, nil
	}
	if err != nil {
		return db.Domain{}, false, fmt.Errorf("load domain: %w", err)
	}
	return d, true, nil
}

func (s *Service) audit(ctx context.Context, d db.Domain, actor uuid.NullUUID, action string, extra map[string]string) {
	if !actor.Valid {
		actor = d.CreatedBy
	}
	meta := map[string]string{"hostname": d.Hostname, "mode": d.Mode}
	for k, v := range extra {
		meta[k] = v
	}
	b, _ := json.Marshal(meta)
	err := s.Q.InsertAudit(ctx, db.InsertAuditParams{
		ActorID: actor, ProjectID: uuid.NullUUID{UUID: d.ProjectID, Valid: true},
		Action: action, Target: text(d.Hostname), Metadata: b,
	})
	if err != nil {
		// The audit row must not undo real work, so it is logged, not returned.
		s.log().Error("domain audit entry failed", "action", action, "domain_id", d.ID, "err", err)
	}
}

// fail moves a domain from status `from` to failed. It reports whether it did
// (false means the domain changed under us, for example it is being removed).
func (s *Service) fail(ctx context.Context, d db.Domain, from, msg string) (bool, error) {
	n, err := s.Q.SetDomainStatusFrom(ctx, db.SetDomainStatusFromParams{
		ID: d.ID, FromStatus: from, Status: string(contracts.DomainFailed), Error: text(msg),
	})
	if err != nil {
		return false, fmt.Errorf("mark domain failed: %w", err)
	}
	if n > 0 {
		s.audit(ctx, d, uuid.NullUUID{}, "domain.failed", map[string]string{"reason": msg})
	}
	return n > 0, nil
}

// queueJob queues a system job (no requested_by) for a domain, unless one of
// that type is already waiting for it.
func (s *Service) queueJob(ctx context.Context, typ contracts.JobType, d db.Domain, delay time.Duration) error {
	payload, _ := json.Marshal(contracts.DomainPayload{DomainID: d.ID.String()})
	_, err := s.Q.InsertDomainJobIfNoneQueued(ctx, db.InsertDomainJobIfNoneQueuedParams{
		Type: string(typ), Payload: payload, ProjectID: d.ProjectID, DelaySecs: delay.Seconds(),
	})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("queue %s: %w", typ, err)
	}
	return nil
}

func lastAttempt(job db.Job) bool { return job.MaxAttempts > 0 && job.Attempts >= job.MaxAttempts }

// findHostname looks a custom hostname up by name at Cloudflare.
func (s *Service) findHostname(ctx context.Context, api cloudflare.API, name string) (cloudflare.CustomHostname, bool, error) {
	all, err := api.ListCustomHostnames(ctx, s.ZoneID)
	if err != nil {
		return cloudflare.CustomHostname{}, false, err
	}
	for _, h := range all {
		if strings.EqualFold(h.Hostname, name) {
			return h, true, nil
		}
	}
	return cloudflare.CustomHostname{}, false, nil
}

// Sync writes or removes the app's dom-<slug>.yml from the database: the
// app's active domains, and nothing at all unless the app itself is active.
// Safe to call at any time and from several jobs.
func (s *Service) Sync(ctx context.Context, appID uuid.UUID) error {
	defer s.lockApp(appID)()
	app, err := s.Q.GetApp(ctx, appID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil // the app is gone; reconcile removes a leftover file
	}
	if err != nil {
		return fmt.Errorf("load app: %w", err)
	}
	var hosts []routes.Host
	redirectTo := ""
	if app.Status == string(contracts.AppActive) {
		ds, err := s.Q.ListDomainsForApp(ctx, appID)
		if err != nil {
			return fmt.Errorf("list domains: %w", err)
		}
		enabled, err := s.Q.GetAppRedirectToPrimary(ctx, appID)
		if err != nil {
			return fmt.Errorf("load redirect setting: %w", err)
		}
		for _, d := range ds {
			if d.Status == string(contracts.DomainActive) {
				hosts = append(hosts, hostOf(d.Hostname))
				if d.IsPrimary {
					redirectTo = redirectTarget(enabled, d.Hostname)
				}
			}
		}
	}
	if err := s.Router.WriteDomainRoutes(ctx, app.Slug, hosts, redirectTo); err != nil {
		return fmt.Errorf("write domain route: %w", err)
	}
	return nil
}

// redirectTarget is the hostname the app's default address redirects to, or ""
// for no redirect. The caller passes only an active primary domain (the database
// also refuses a primary that is not active); a wildcard is never a target.
func redirectTarget(enabled bool, primary string) string {
	if !enabled || primary == "" || strings.HasPrefix(primary, "*.") {
		return ""
	}
	return primary
}

func hostOf(name string) routes.Host {
	if strings.HasPrefix(name, "*.") {
		return routes.Host{Name: strings.TrimPrefix(name, "*."), Wildcard: true}
	}
	return routes.Host{Name: name}
}
