package cfaccount

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/ashis05/modulo/agent/internal/cloudflare"
	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/agent/internal/dockerx"
	"github.com/ashis05/modulo/agent/internal/queue"
	"github.com/ashis05/modulo/contracts"
	"github.com/google/uuid"
)

// What the admin reads when a step fails. Each names the permission to fix.
const (
	msgCannotOpen   = "modulo could not open the saved token. Replace the token."
	msgRejected     = "Cloudflare rejected this token: it is wrong, expired or revoked. Create a new token with the permissions Account / Cloudflare Tunnel / Edit, Zone / DNS / Edit and Zone / Zone / Read, then replace the token."
	msgNoZoneRead   = "The token cannot list zones. Add the permission Zone / Zone / Read, and under Zone Resources include the zone you want to use. Then replace the token."
	msgNoZones      = "The token can see no zone that Modulo may use. Under Zone Resources, include the zone you want to use (Include, Specific zone). Then replace the token."
	msgNoDNS        = "The token cannot read or edit DNS records. Add the permission Zone / DNS / Edit, for the zone you want to use. Then replace the token."
	msgNoTunnel     = "The token cannot manage tunnels, or the Account ID is not the token's account. Add the permission Account / Cloudflare Tunnel / Edit, include the right account under Account Resources, and check the Account ID. Then replace the token."
	msgNoConnector  = "Account domains are not set up on this server (the connector image is not configured). Ask the platform admin."
	msgNoConnection = "The connector started but the tunnel never reported a connection. Replace the token to try again."
)

func (s *Service) waitInterval() time.Duration {
	if s.WaitInterval > 0 {
		return s.WaitInterval
	}
	return 3 * time.Second
}

func (s *Service) waitTimeout() time.Duration {
	if s.WaitTimeout > 0 {
		return s.WaitTimeout
	}
	return 90 * time.Second
}

// Connect is the cf_connect job. Every step is safe to repeat: the tunnel is
// found by name before one is created, the ingress is rebuilt from the
// database, and the connector replaces a container of the same name.
//
// A rejected token or a missing permission is permanent: the account is set to
// "error" with a message naming what to fix. Anything else (network, 5xx) is a
// normal retry, and on the last attempt the account is set to "error" too.
func (s *Service) Connect(ctx context.Context, job db.Job) error {
	a, ok, err := s.loadAccount(ctx, job.Payload)
	if err != nil {
		return queue.Permanent(err)
	}
	if !ok || a.Status == string(contracts.CfDisconnecting) {
		return nil
	}
	fail := func(msg string, cause error) error { return s.connectFailed(ctx, a, msg, cause) }

	if s.ConnectorImage == "" || s.Docker == nil {
		return fail(msgNoConnector, errors.New("connector image not configured"))
	}
	api, err := s.token(ctx, a.ID)
	if err != nil {
		return fail(msgCannotOpen, err)
	}

	// 1. The token is real and active.
	if err := api.VerifyToken(ctx, a.AccountID); err != nil {
		return s.stepFailed(ctx, a, job, msgRejected, "verify the token", err)
	}
	// 2. Zone Read, and which zones. The platform's own zone is never offered.
	all, err := api.ListZones(ctx)
	if err != nil {
		return s.stepFailed(ctx, a, job, msgNoZoneRead, "list zones", err)
	}
	var zones []cloudflare.Zone
	for _, z := range all {
		if !s.insideBase(z.Name) {
			zones = append(zones, z)
		}
	}
	if len(zones) == 0 {
		return fail(msgNoZones, errors.New("no usable zone"))
	}
	// 3. DNS permission: a read of a name that cannot exist.
	if _, err := api.ListDNSRecords(ctx, zones[0].ID, "modulo-permission-check."+zones[0].Name); err != nil {
		return s.stepFailed(ctx, a, job, msgNoDNS, "check DNS access", err)
	}
	// 4. The tunnel: reuse one of ours by name, else create it.
	slug, err := s.Q.GetProjectSlug(ctx, a.ProjectID)
	if err != nil {
		return fmt.Errorf("load project: %w", err)
	}
	name := TunnelName(slug)
	tun, found, err := api.FindTunnelByName(ctx, a.AccountID, name)
	if err != nil {
		return s.stepFailed(ctx, a, job, msgNoTunnel, "look up the tunnel", err)
	}
	if !found {
		tun, err = api.CreateTunnel(ctx, a.AccountID, name)
		if errors.Is(err, cloudflare.ErrConflict) {
			// Made by a retry that crashed before it saved the id.
			tun, found, err = api.FindTunnelByName(ctx, a.AccountID, name)
			if err == nil && !found {
				err = errors.New("the tunnel exists but cannot be found")
			}
		}
		if err != nil {
			return s.stepFailed(ctx, a, job, msgNoTunnel, "create the tunnel", err)
		}
	}
	if _, err := s.Q.SetCfAccountTunnel(ctx, db.SetCfAccountTunnelParams{ID: a.ID, TunnelID: tun.ID, TunnelName: tun.Name}); err != nil {
		return fmt.Errorf("save the tunnel: %w", err)
	}
	// 5. Ingress from the database: just the 404 rule for a new account, and
	// the existing domains again when the token of a connected account is replaced.
	if err := s.putIngress(ctx, api, a.ID, a.AccountID, tun.ID, uuid.Nil); err != nil {
		return s.stepFailed(ctx, a, job, msgNoTunnel, "set the tunnel's routes", err)
	}
	// 6. The connector. The tunnel token goes straight into the container's
	// environment and nowhere else.
	tok, err := api.TunnelToken(ctx, a.AccountID, tun.ID)
	if err != nil {
		return s.stepFailed(ctx, a, job, msgNoTunnel, "get the tunnel token", err)
	}
	connector := ConnectorName(a.ID)
	if err := s.Docker.RunConnector(ctx, dockerx.ConnectorSpec{
		Name: connector, Image: s.ConnectorImage, TunnelToken: tok, CfAccountID: a.ID.String(),
	}); err != nil {
		return s.stepFailed(ctx, a, job, "modulo could not start the connector container.", "start the connector", err)
	}
	// 7. Wait for the tunnel to report a connection.
	if up, err := s.waitConnected(ctx, api, a.AccountID, tun.ID); err != nil {
		return s.stepFailed(ctx, a, job, msgNoConnection, "wait for the tunnel", err)
	} else if !up {
		err := errors.New("the tunnel has no connection yet")
		if lastAttempt(job) {
			return fail(msgNoConnection, err)
		}
		return err
	}

	zj, _ := json.Marshal(nonNilZones(zones))
	if n, err := s.Q.SetCfAccountConnected(ctx, db.SetCfAccountConnectedParams{ID: a.ID, ConnectorContainer: connector, Zones: zj}); err != nil {
		return fmt.Errorf("mark the account connected: %w", err)
	} else if n == 0 {
		return nil // being disconnected meanwhile
	}
	s.auditAccount(ctx, a, job.RequestedBy, "cf.connected", map[string]string{"zones": fmt.Sprint(len(zones))})
	return nil
}

func nonNilZones(z []cloudflare.Zone) []cloudflare.Zone {
	if z == nil {
		return []cloudflare.Zone{}
	}
	return z
}

// waitConnected polls TunnelConnected until it is true or the timeout passes.
func (s *Service) waitConnected(ctx context.Context, api cloudflare.API, accountID, tunnelID string) (bool, error) {
	deadline := time.Now().Add(s.waitTimeout())
	for {
		up, err := api.TunnelConnected(ctx, accountID, tunnelID)
		if err != nil {
			return false, err
		}
		if up {
			return true, nil
		}
		if time.Now().After(deadline) {
			return false, nil
		}
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-time.After(s.waitInterval()):
		}
	}
}

// connectFailed ends a connect for good: the account shows the message.
func (s *Service) connectFailed(ctx context.Context, a db.GetCfAccountRow, msg string, cause error) error {
	n, err := s.Q.SetCfAccountStatus(ctx, db.SetCfAccountStatusParams{ID: a.ID, Status: string(contracts.CfError), Error: textOf(msg)})
	if err != nil {
		return fmt.Errorf("mark the account failed: %w", err)
	}
	if n > 0 {
		s.auditAccount(ctx, a, uuid.NullUUID{}, "cf.connect_failed", map[string]string{"reason": msg})
	}
	return queue.Permanent(cause)
}

// stepFailed decides what a failed Cloudflare or Docker call means. A rejected
// token ends the job with the step's message; anything else retries, and on
// the last attempt ends the job with Cloudflare's own words.
func (s *Service) stepFailed(ctx context.Context, a db.GetCfAccountRow, job db.Job, msg, what string, err error) error {
	wrapped := fmt.Errorf("%s: %w", what, err)
	switch {
	case errors.Is(err, cloudflare.ErrUnauthorized) || errors.Is(err, cloudflare.ErrNotFound) && what != "wait for the tunnel":
		return s.connectFailed(ctx, a, msg, wrapped)
	case lastAttempt(job):
		return s.connectFailed(ctx, a, "Could not "+what+": "+message(err), wrapped)
	}
	return wrapped
}
