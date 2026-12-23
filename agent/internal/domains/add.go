package domains

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/ashis05/modulo/agent/internal/cloudflare"
	"github.com/ashis05/modulo/agent/internal/config"
	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/agent/internal/hostname"
	"github.com/ashis05/modulo/agent/internal/queue"
	"github.com/ashis05/modulo/contracts"
	"github.com/jackc/pgx/v5"
)

// firstPoll is how long after domain_add the first domain_verify runs.
const firstPoll = time.Minute

// Add is the domain_add job. The panel already inserted the row (pending,
// with its deadline) and checked the requester's role; the queue checked it
// again before this runs.
//
// It is safe to retry. The one dangerous window is between creating the
// hostname at Cloudflare and saving its id, so before creating anything it
// looks for a hostname of that name already there and adopts it (only if no
// other row holds that id).
func (s *Service) Add(ctx context.Context, job db.Job) error {
	d, ok, err := s.loadDomain(ctx, job.Payload)
	if err != nil {
		return queue.Permanent(err)
	}
	if !ok || d.Status != string(contracts.DomainPending) {
		return nil // removed, or already handled
	}
	if d.Mode == string(contracts.DomainModeAccount) {
		if s.Account == nil {
			_, err := s.fail(ctx, d, string(contracts.DomainPending), "Cloudflare account domains are not available on this server")
			return permanentIf(err, errors.New("account domains are not available"))
		}
		return s.Account.Add(ctx, job, d)
	}
	if r := hostname.Validate(d.Hostname, contracts.DomainModeSaas, s.BaseDomain); r != hostname.OK {
		_, err := s.fail(ctx, d, string(contracts.DomainPending), "This hostname is not allowed ("+string(r)+").")
		return permanentIf(err, fmt.Errorf("hostname refused: %s", r))
	}
	app, err := s.Q.GetApp(ctx, d.AppID)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && app.Status != string(contracts.AppActive)) {
		_, err := s.fail(ctx, d, string(contracts.DomainPending), "The app is being deleted.")
		return permanentIf(err, errors.New("the app is being deleted"))
	}
	if err != nil {
		return fmt.Errorf("load app: %w", err)
	}

	api, err := s.api()
	if err != nil {
		return s.notConfigured(ctx, d, err)
	}

	if !d.CfHostnameID.Valid || d.CfHostnameID.String == "" {
		h, done, err := s.ensureHostname(ctx, api, d, job)
		if err != nil || done {
			return err
		}
		if err := s.saveHostname(ctx, d, h); err != nil {
			return err
		}
		d.CfHostnameID = text(h.ID)
	}

	s.audit(ctx, d, job.RequestedBy, "domain.added", nil)
	return s.queueJob(ctx, contracts.JobDomainVerify, d, firstPoll)
}

// ensureHostname adopts or creates the custom hostname. done is true when the
// domain was marked failed and the job is over (err then carries the job result).
func (s *Service) ensureHostname(ctx context.Context, api cloudflare.API, d db.Domain, job db.Job) (h cloudflare.CustomHostname, done bool, err error) {
	pending := string(contracts.DomainPending)
	adopted, found, err := s.adoptable(ctx, api, d)
	switch {
	case errors.Is(err, errOwned):
		_, ferr := s.fail(ctx, d, pending, "Cloudflare already has this hostname registered to something else.")
		return h, true, permanentIf(ferr, err)
	case err != nil:
		return h, true, s.cloudflareError(ctx, d, job, "look up the hostname", err)
	case found:
		return adopted, false, nil
	}

	n, err := api.CountCustomHostnames(ctx, s.ZoneID)
	if err != nil {
		return h, true, s.cloudflareError(ctx, d, job, "count hostnames", err)
	}
	if n >= s.limit() {
		_, ferr := s.fail(ctx, d, pending, fmt.Sprintf("Limit reached: this server allows %d custom domains. Remove one first.", s.limit()))
		return h, true, ferr // the job itself succeeded; nothing was created
	}

	h, err = api.CreateCustomHostname(ctx, s.ZoneID, cloudflare.CreateHostnameInput{Hostname: d.Hostname})
	if errors.Is(err, cloudflare.ErrConflict) {
		// Created by an earlier attempt or by someone else: look again.
		adopted, found, lerr := s.adoptable(ctx, api, d)
		switch {
		case errors.Is(lerr, errOwned):
			_, ferr := s.fail(ctx, d, pending, "Cloudflare already has this hostname registered to something else.")
			return h, true, permanentIf(ferr, lerr)
		case lerr != nil:
			return h, true, s.cloudflareError(ctx, d, job, "look up the hostname", lerr)
		case found:
			return adopted, false, nil
		}
	}
	if err != nil {
		return h, true, s.cloudflareError(ctx, d, job, "create the hostname", err)
	}
	return h, false, nil
}

var errOwned = errors.New("cloudflare hostname belongs to another domain")

// adoptable finds a hostname with this name at Cloudflare. It returns errOwned
// when another row already holds that id.
func (s *Service) adoptable(ctx context.Context, api cloudflare.API, d db.Domain) (cloudflare.CustomHostname, bool, error) {
	h, found, err := s.findHostname(ctx, api, d.Hostname)
	if err != nil || !found {
		return cloudflare.CustomHostname{}, false, err
	}
	other, err := s.Q.GetDomainByCfHostnameID(ctx, text(h.ID))
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return h, true, nil
	case err != nil:
		return cloudflare.CustomHostname{}, false, fmt.Errorf("check hostname owner: %w", err)
	case other.ID == d.ID:
		return h, true, nil
	}
	return cloudflare.CustomHostname{}, false, errOwned
}

func (s *Service) saveHostname(ctx context.Context, d db.Domain, h cloudflare.CustomHostname) error {
	records, _ := json.Marshal(nonNil(h.Records))
	_, err := s.Q.SetDomainCloudflare(ctx, db.SetDomainCloudflareParams{
		ID: d.ID, CfHostnameID: text(h.ID), CfZoneID: text(s.ZoneID),
		VerificationStatus: text(h.Status), SslStatus: text(h.SSLStatus), Records: records,
	})
	if err != nil {
		return fmt.Errorf("save hostname: %w", err)
	}
	return nil
}

func nonNil(r []cloudflare.DNSRecord) []cloudflare.DNSRecord {
	if r == nil {
		return []cloudflare.DNSRecord{}
	}
	return r
}

// notConfigured ends a job whose domain can't be handled without the platform
// token: the row says so, the job fails permanently, nothing else is touched.
func (s *Service) notConfigured(ctx context.Context, d db.Domain, err error) error {
	if !errors.Is(err, config.ErrCloudflareNotConfigured) {
		return fmt.Errorf("get the Cloudflare client: %w", err)
	}
	_, ferr := s.fail(ctx, d, string(contracts.DomainPending), NotConfiguredMessage)
	return permanentIf(ferr, config.ErrCloudflareNotConfigured)
}

// cloudflareError decides what a failed Cloudflare call means for a pending
// domain. A rejected token or a hostname Cloudflare won't take is the end of
// it (the reason is stored); everything else (network, 5xx, rate limit) is a
// normal retry, and on the last attempt the domain is failed with the reason.
func (s *Service) cloudflareError(ctx context.Context, d db.Domain, job db.Job, what string, err error) error {
	wrapped := fmt.Errorf("%s: %w", what, err)
	pending := string(contracts.DomainPending)
	switch {
	case errors.Is(err, cloudflare.ErrUnauthorized):
		_, ferr := s.fail(ctx, d, pending, "Cloudflare rejected the platform token. Ask the platform admin.")
		return permanentIf(ferr, wrapped)
	case errors.Is(err, cloudflare.ErrConflict):
		_, ferr := s.fail(ctx, d, pending, "Cloudflare refused the hostname: "+message(err))
		return permanentIf(ferr, wrapped)
	case lastAttempt(job):
		_, ferr := s.fail(ctx, d, pending, "Cloudflare did not accept the hostname: "+message(wrapped))
		if ferr != nil {
			return ferr
		}
	}
	return wrapped
}

// permanentIf returns the database error if there is one, else a permanent
// error for the job (retrying cannot help).
func permanentIf(dbErr, reason error) error {
	if dbErr != nil {
		return dbErr
	}
	return queue.Permanent(reason)
}
