package cfaccount

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/ashis05/modulo/agent/internal/cloudflare"
	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/agent/internal/hostname"
	"github.com/ashis05/modulo/agent/internal/queue"
	"github.com/ashis05/modulo/contracts"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// recordMarker is the comment on every DNS record Modulo creates. It lets a
// retry adopt its own record and, more important, lets everything else be
// recognised as not ours and left alone. The text must stay as it is, or records
// already made would stop being ours.
func recordMarker(domainID uuid.UUID) string { return "modulo:" + domainID.String() }

// verifyAfterSyncFailure is when domain_verify re-writes the route file
// after Add activated the domain but the file write failed.
const verifyAfterSyncFailure = time.Minute

// Add is domains.AccountDomains.Add: the Mode 2 half of domain_add. The panel
// already inserted the pending row; the queue already re-checked the role.
//
// Order: validate, resolve the zone from what the token can see, refuse if a
// record already points that name somewhere, create the proxied CNAME, rebuild
// the tunnel's ingress from the database, check the tunnel has a connection,
// mark the domain active, write the route file. Safe to run twice: the record
// is found again by id or by its marker.
func (s *Service) Add(ctx context.Context, job db.Job, d db.Domain) error {
	pending := string(contracts.DomainPending)
	failD := func(msg string, cause error) error {
		return s.failDomain(ctx, d, pending, msg, cause)
	}
	if d.Status != pending {
		return nil
	}
	if r := hostname.Validate(d.Hostname, contracts.DomainModeAccount, s.BaseDomain); r != hostname.OK {
		return failD("This hostname is not allowed ("+string(r)+").", fmt.Errorf("hostname refused: %s", r))
	}
	app, err := s.Q.GetApp(ctx, d.AppID)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && app.Status != string(contracts.AppActive)) {
		return failD("The app is being deleted.", errors.New("the app is being deleted"))
	}
	if err != nil {
		return fmt.Errorf("load app: %w", err)
	}
	if !d.CfAccountID.Valid {
		return failD("This domain has no Cloudflare account.", errors.New("account domain without an account"))
	}
	acct, err := s.Q.GetCfAccount(ctx, d.CfAccountID.UUID)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && (acct.Status != string(contracts.CfConnected) || !acct.TunnelID.Valid)) {
		return failD("The Cloudflare account is not connected.", errors.New("account not connected"))
	}
	if err != nil {
		return fmt.Errorf("load account: %w", err)
	}
	api, err := s.token(ctx, acct.ID)
	if err != nil {
		return failD("Modulo could not use the saved Cloudflare token. Replace the token on the Cloudflare accounts page.", err)
	}

	zone, err := s.resolveZone(ctx, api, d.Hostname)
	switch {
	case errors.Is(err, cloudflare.ErrZoneNotFound):
		return failD("This name is not inside any zone the connected token can see.", err)
	case errors.Is(err, errBadZone):
		return failD("This name is not allowed.", err)
	case err != nil:
		return s.retryOrFail(ctx, d, job, "find the zone", err)
	}

	target := acct.TunnelID.String + ".cfargotunnel.com"
	if d.CfDnsRecordID.String == "" {
		id, err := s.ensureRecord(ctx, api, zone, d, target)
		switch {
		case errors.Is(err, errRecordExists):
			return failD("A DNS record already exists for this name. Modulo did not change it. Remove or rename that record in Cloudflare, then add the domain again.", err)
		case errors.Is(err, cloudflare.ErrUnauthorized):
			return failD("The token cannot edit DNS records in this zone. Add the permission Zone / DNS / Edit, and include this zone under Zone Resources. Then replace the token.", err)
		case err != nil:
			return s.retryOrFail(ctx, d, job, "create the DNS record", err)
		}
		if _, err := s.Q.SetDomainCloudflare(ctx, db.SetDomainCloudflareParams{
			ID: d.ID, CfDnsRecordID: textOf(id), CfZoneID: textOf(zone.ID),
		}); err != nil {
			return fmt.Errorf("save the DNS record: %w", err)
		}
	}

	if err := s.putIngress(ctx, api, acct.ID, acct.AccountID, acct.TunnelID.String, d.ID); err != nil {
		if errors.Is(err, cloudflare.ErrUnauthorized) {
			return failD("The token cannot edit the tunnel. Give it Account > Cloudflare Tunnel > Edit.", err)
		}
		return s.retryOrFail(ctx, d, job, "update the tunnel's routes", err)
	}
	up, err := api.TunnelConnected(ctx, acct.AccountID, acct.TunnelID.String)
	if err != nil {
		return s.retryOrFail(ctx, d, job, "check the tunnel", err)
	}
	if !up {
		return s.retryOrFail(ctx, d, job, "check the tunnel", errors.New("the tunnel has no connection"))
	}

	n, err := s.Q.SetDomainStatusFrom(ctx, db.SetDomainStatusFromParams{ID: d.ID, FromStatus: pending, Status: string(contracts.DomainActive)})
	if err != nil {
		return fmt.Errorf("mark domain active: %w", err)
	}
	if n == 0 {
		return nil // removed or changed under us; its own job cleans up
	}
	s.auditDomain(ctx, d, job.RequestedBy, "domain.active", map[string]string{"zone": zone.Name})
	if err := s.Routes.Sync(ctx, d.AppID); err != nil {
		// The domain is active but the file is not written. domain_verify
		// re-writes it for an active domain.
		s.queueVerify(ctx, d)
		return fmt.Errorf("write the domain route: %w", err)
	}
	return nil
}

var (
	errRecordExists = errors.New("a DNS record already exists for this name")
	errBadZone      = errors.New("zone does not contain the hostname")
)

// resolveZone finds the zone the token can see that contains the hostname, and
// double-checks the answer: the name must really be inside it, and neither may
// be the platform domain.
func (s *Service) resolveZone(ctx context.Context, api cloudflare.API, host string) (cloudflare.Zone, error) {
	z, err := api.FindZone(ctx, host)
	if err != nil {
		return cloudflare.Zone{}, err
	}
	bare := strings.TrimPrefix(host, "*.")
	if z.ID == "" || z.Name == "" || (bare != z.Name && !strings.HasSuffix(bare, "."+z.Name)) || s.insideBase(z.Name) || s.insideBase(host) {
		return cloudflare.Zone{}, errBadZone
	}
	return z, nil
}

// ensureRecord returns the id of the proxied CNAME for the domain. If a record
// of A, AAAA or CNAME type already has the name it is adopted only when it
// carries this domain's marker and points at the tunnel; anything else is
// somebody else's and errRecordExists is returned with nothing changed.
func (s *Service) ensureRecord(ctx context.Context, api cloudflare.API, zone cloudflare.Zone, d db.Domain, target string) (string, error) {
	existing, err := api.ListDNSRecords(ctx, zone.ID, d.Hostname)
	if err != nil {
		return "", err
	}
	for _, r := range existing {
		switch strings.ToUpper(r.Type) {
		case "A", "AAAA", "CNAME":
			if r.Comment == recordMarker(d.ID) && strings.EqualFold(r.Content, target) {
				return r.ID, nil
			}
			return "", errRecordExists
		}
	}
	id, err := api.CreateDNSRecord(ctx, zone.ID, cloudflare.DNSRecordInput{
		Name: d.Hostname, Content: target, Proxied: true, Comment: recordMarker(d.ID),
	})
	if errors.Is(err, cloudflare.ErrConflict) {
		return "", errRecordExists // somebody created one between the list and the create
	}
	return id, err
}

// Remove is domains.AccountDomains.Remove: delete the DNS record Modulo created
// and rebuild the tunnel's ingress without the domain. Missing things are
// success. It never deletes the row. The caller has already marked the domain
// 'removing' and dropped its route file.
func (s *Service) Remove(ctx context.Context, d db.Domain) error {
	if !d.CfAccountID.Valid {
		return nil
	}
	acct, err := s.Q.GetCfAccount(ctx, d.CfAccountID.UUID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil // the account is gone, and so is everything of ours in it
	}
	if err != nil {
		return fmt.Errorf("load account: %w", err)
	}
	api, err := s.token(ctx, acct.ID)
	if err != nil {
		return fmt.Errorf("open the account token (disconnect the account if it was revoked): %w", err)
	}
	if err := s.removeRecord(ctx, api, d); err != nil {
		return err
	}
	if acct.TunnelID.Valid && acct.Status != string(contracts.CfDisconnecting) {
		err := s.putIngress(ctx, api, acct.ID, acct.AccountID, acct.TunnelID.String, uuid.Nil)
		if err != nil && !errors.Is(err, cloudflare.ErrNotFound) {
			return err
		}
	}
	return nil
}

// removeRecord deletes the record Modulo created for the domain: by the saved
// id, or, when the id was never saved, the record carrying the marker. A
// record without the marker is never touched.
func (s *Service) removeRecord(ctx context.Context, api cloudflare.API, d db.Domain) error {
	zoneID, recordID := d.CfZoneID.String, d.CfDnsRecordID.String
	if recordID != "" && zoneID != "" {
		if err := api.DeleteDNSRecord(ctx, zoneID, recordID); err != nil && !errors.Is(err, cloudflare.ErrNotFound) {
			return fmt.Errorf("delete the DNS record: %w", err)
		}
		return nil
	}
	// The agent may have crashed between creating the record and saving its id.
	zone, err := s.resolveZone(ctx, api, d.Hostname)
	if errors.Is(err, cloudflare.ErrZoneNotFound) || errors.Is(err, errBadZone) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("find the zone: %w", err)
	}
	existing, err := api.ListDNSRecords(ctx, zone.ID, d.Hostname)
	if err != nil {
		return fmt.Errorf("look up the DNS record: %w", err)
	}
	for _, r := range existing {
		if r.Comment == recordMarker(d.ID) {
			if err := api.DeleteDNSRecord(ctx, zone.ID, r.ID); err != nil && !errors.Is(err, cloudflare.ErrNotFound) {
				return fmt.Errorf("delete the DNS record: %w", err)
			}
		}
	}
	return nil
}

// failDomain moves a domain from `from` to failed with a message and ends the job.
func (s *Service) failDomain(ctx context.Context, d db.Domain, from, msg string, cause error) error {
	n, err := s.Q.SetDomainStatusFrom(ctx, db.SetDomainStatusFromParams{ID: d.ID, FromStatus: from, Status: string(contracts.DomainFailed), Error: textOf(msg)})
	if err != nil {
		return fmt.Errorf("mark domain failed: %w", err)
	}
	if n > 0 {
		s.auditDomain(ctx, d, uuid.NullUUID{}, "domain.failed", map[string]string{"reason": msg})
	}
	return queue.Permanent(cause)
}

// retryOrFail retries a transient problem, and on the last attempt fails the domain.
func (s *Service) retryOrFail(ctx context.Context, d db.Domain, job db.Job, what string, err error) error {
	wrapped := fmt.Errorf("%s: %w", what, err)
	if lastAttempt(job) {
		return s.failDomain(ctx, d, string(contracts.DomainPending), "Could not "+what+": "+message(err), wrapped)
	}
	return wrapped
}
