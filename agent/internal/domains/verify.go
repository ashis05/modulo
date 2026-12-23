package domains

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/ashis05/modulo/agent/internal/cloudflare"
	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/contracts"
	"github.com/google/uuid"
)

// PollDelay is how long to wait before the next domain_verify:
// 1 minute while the domain is under 10 minutes old, 5 minutes until it is a
// day old, 30 minutes after that.
func PollDelay(age time.Duration) time.Duration {
	switch {
	case age < 10*time.Minute:
		return time.Minute
	case age < 24*time.Hour:
		return 5 * time.Minute
	default:
		return 30 * time.Minute
	}
}

// errorPollDelay keeps the chain alive when a poll has used all its attempts.
const errorPollDelay = 30 * time.Minute

// Verify is the domain_verify job: one look at Cloudflare, then either an
// end state or a delayed copy of itself. It holds no build slot (the queue
// reserves those for build jobs only), and it stops as soon as the domain is
// no longer pending, so a removed domain ends the chain.
func (s *Service) Verify(ctx context.Context, job db.Job) error {
	d, ok, err := s.loadDomain(ctx, job.Payload)
	if err != nil {
		return err
	}
	if !ok {
		return nil // removed
	}
	if d.Status == string(contracts.DomainActive) {
		// A retry after the route write failed: make the file match.
		return s.Sync(ctx, d.AppID)
	}
	if d.Status != string(contracts.DomainPending) || d.Mode != string(contracts.DomainModeSaas) {
		return nil
	}
	pending := string(contracts.DomainPending)

	// The 7-day limit comes first: it must work even if Cloudflare says nothing useful.
	expired := !s.now().Before(d.DeadlineAt)

	api, err := s.api()
	if err != nil {
		return s.notConfigured(ctx, d, err)
	}

	if !d.CfHostnameID.Valid || d.CfHostnameID.String == "" {
		// domain_add has not saved the hostname yet (it is retrying).
		if expired {
			_, err := s.fail(ctx, d, pending, "Not verified in 7 days.")
			return err
		}
		return s.queueJob(ctx, contracts.JobDomainVerify, d, PollDelay(s.now().Sub(d.CreatedAt)))
	}

	if expired {
		// Delete at Cloudflare first: if that fails the job retries and the row is still pending.
		if err := api.DeleteCustomHostname(ctx, s.zone(d), d.CfHostnameID.String); err != nil && !errors.Is(err, cloudflare.ErrNotFound) {
			return s.pollError(ctx, d, job, fmt.Errorf("delete the expired hostname: %w", err))
		}
		_, err := s.fail(ctx, d, pending, "Not verified in 7 days. Check the DNS records and add the domain again.")
		return err
	}

	h, err := api.GetCustomHostname(ctx, s.zone(d), d.CfHostnameID.String)
	if errors.Is(err, cloudflare.ErrNotFound) {
		_, err := s.fail(ctx, d, pending, "Cloudflare no longer has this hostname. Remove the domain and add it again.")
		return err
	}
	if err != nil {
		return s.pollError(ctx, d, job, fmt.Errorf("get the hostname: %w", err))
	}

	records, _ := json.Marshal(nonNil(h.Records))
	if _, err := s.Q.SetDomainCloudflare(ctx, db.SetDomainCloudflareParams{
		ID: d.ID, VerificationStatus: text(h.Status), SslStatus: text(h.SSLStatus), Records: records,
	}); err != nil {
		return fmt.Errorf("save hostname state: %w", err)
	}

	switch {
	case h.Status == cloudflare.HostnameActive && h.SSLStatus == cloudflare.SSLActive:
		n, err := s.Q.SetDomainStatusFrom(ctx, db.SetDomainStatusFromParams{
			ID: d.ID, FromStatus: pending, Status: string(contracts.DomainActive),
		})
		if err != nil {
			return fmt.Errorf("activate domain: %w", err)
		}
		if n == 0 {
			return nil // removed while we looked
		}
		if err := s.Sync(ctx, d.AppID); err != nil {
			return err // the row is active; the retry (or reconcile) writes the file
		}
		s.audit(ctx, d, uuid.NullUUID{}, "domain.active", nil)
		return nil
	case badHostname(h):
		reason := strings.Join(h.Errors, "; ")
		if reason == "" {
			reason = "Cloudflare reports the hostname as " + h.Status + " (SSL: " + h.SSLStatus + ")."
		}
		_, err := s.fail(ctx, d, pending, reason)
		return err
	}
	return s.queueJob(ctx, contracts.JobDomainVerify, d, PollDelay(s.now().Sub(d.CreatedAt)))
}

// pollError is a normal job error (the queue's back-off applies). On the last
// attempt it also queues a delayed poll so the chain does not die.
func (s *Service) pollError(ctx context.Context, d db.Domain, job db.Job, err error) error {
	if lastAttempt(job) {
		if qerr := s.queueJob(ctx, contracts.JobDomainVerify, d, errorPollDelay); qerr != nil {
			s.log().Error("could not keep the poll chain alive", "domain_id", d.ID, "err", qerr)
		}
	}
	return err
}

// badHostname is a state Cloudflare will not leave on its own.
func badHostname(h cloudflare.CustomHostname) bool {
	switch h.Status {
	case "blocked", "moved", "deleted", "pending_deletion", "pending_blocked":
		return true
	}
	switch {
	case strings.HasSuffix(h.SSLStatus, "_timed_out"), h.SSLStatus == "expired", h.SSLStatus == "deleted":
		return true
	}
	return false
}
