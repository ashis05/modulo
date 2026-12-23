package cfaccount

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/ashis05/modulo/agent/internal/config"
	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/agent/internal/dockerx"
	"github.com/ashis05/modulo/contracts"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Reconcile repairs Mode 2 state. It never fails the reconcile job itself: it
// returns what went wrong so the caller can log it.
//
//  1. a connecting account, a disconnecting account, or a pending or removing
//     Mode 2 domain with no waiting or running job gets one again (the domain
//     reconcile skips Mode 2);
//  2. a connector whose account is not connected or connecting is removed;
//  3. a connected account whose connector is missing or stopped gets it again.
func (s *Service) Reconcile(ctx context.Context) error {
	accts, err := s.Q.ListCfAccounts(ctx)
	if err != nil {
		return fmt.Errorf("list accounts: %w", err)
	}
	var errs []error
	for _, a := range accts {
		var typ contracts.JobType
		switch a.Status {
		case string(contracts.CfConnecting):
			typ = contracts.JobCfConnect
		case string(contracts.CfDisconnecting):
			typ = contracts.JobCfDisconnect
		default:
			continue
		}
		payload, _ := json.Marshal(contracts.CfAccountPayload{CfAccountID: a.ID.String()})
		_, err := s.Q.InsertCfJobIfNoneOpen(ctx, db.InsertCfJobIfNoneOpenParams{Type: string(typ), Payload: payload, ProjectID: a.ProjectID})
		switch {
		case errors.Is(err, pgx.ErrNoRows):
		case err != nil:
			errs = append(errs, fmt.Errorf("re-queue %s: %w", typ, err))
		default:
			s.log().Info("reconcile: re-queued a lost account job", "type", string(typ), "account_id", a.ID)
		}
	}

	open, err := s.Q.ListOpenAccountDomains(ctx)
	if err != nil {
		errs = append(errs, fmt.Errorf("list open account domains: %w", err))
	}
	for _, d := range open {
		typ := contracts.JobDomainAdd
		if d.Status == string(contracts.DomainRemoving) {
			typ = contracts.JobDomainRemove
		}
		payload, _ := json.Marshal(contracts.DomainPayload{DomainID: d.ID.String()})
		_, err := s.Q.InsertDomainJobIfNoneOpen(ctx, db.InsertDomainJobIfNoneOpenParams{Type: string(typ), Payload: payload, ProjectID: d.ProjectID})
		switch {
		case errors.Is(err, pgx.ErrNoRows):
		case err != nil:
			errs = append(errs, fmt.Errorf("re-queue %s: %w", typ, err))
		default:
			s.log().Info("reconcile: re-queued a lost domain job", "type", string(typ), "domain_id", d.ID)
		}
	}

	if s.Docker != nil {
		if err := s.reconcileConnectors(ctx, accts); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (s *Service) reconcileConnectors(ctx context.Context, accts []db.ListCfAccountsRow) error {
	keep := map[string]db.ListCfAccountsRow{}
	for _, a := range accts {
		if a.Status == string(contracts.CfConnected) || a.Status == string(contracts.CfConnecting) {
			keep[a.ID.String()] = a
		}
	}
	list, err := s.Docker.ListByLabel(ctx, map[string]string{contracts.LabelCfAccount: ""})
	if err != nil {
		return fmt.Errorf("list connectors: %w", err)
	}
	var errs []error
	have := map[string]bool{}
	stale := map[string][]string{}
	for _, c := range list {
		id := contracts.LabelValueOf(c.Labels, contracts.LabelCfAccount)
		if _, ok := keep[id]; !ok {
			if err := s.Docker.RemoveConnector(ctx, c.Name); err != nil {
				errs = append(errs, fmt.Errorf("remove a stray connector: %w", err))
				continue
			}
			s.log().Info("reconcile: removed a connector with no connected account", "container", c.Name)
			continue
		}
		// A connector under another name than the one in force (CONNECTOR_PREFIX
		// was changed) does not count: it is replaced below, new one first.
		want := ""
		if uid, perr := uuid.Parse(id); perr == nil {
			want = ConnectorName(uid)
		}
		if c.Name != want {
			stale[id] = append(stale[id], c.Name)
			continue
		}
		if c.Running {
			have[id] = true
		}
	}
	if s.ConnectorImage == "" {
		return errors.Join(errs...)
	}
	for id, a := range keep {
		if a.Status != string(contracts.CfConnected) || !a.TunnelID.Valid {
			continue
		}
		if !have[id] {
			if err := s.startConnector(ctx, a); err != nil {
				errs = append(errs, fmt.Errorf("restart the connector of %s: %w", a.Name, err))
				continue // the running one keeps serving the tunnel
			}
		}
		// The connector under the current name runs: the other one can go. Two connectors
		// on one tunnel are fine for the moment between the two calls.
		for _, old := range stale[id] {
			if err := s.Docker.RemoveConnector(ctx, old); err != nil {
				errs = append(errs, fmt.Errorf("remove the old connector %s: %w", old, err))
				continue
			}
			s.log().Info("reconcile: replaced a connector with the one under the current name", "old", old, "container", ConnectorName(a.ID))
		}
	}
	return errors.Join(errs...)
}

// startConnector starts a connected account's connector again.
func (s *Service) startConnector(ctx context.Context, a db.ListCfAccountsRow) error {
	api, err := s.token(ctx, a.ID)
	if err != nil {
		return err
	}
	tok, err := api.TunnelToken(ctx, a.AccountID, a.TunnelID.String)
	if err != nil {
		return err
	}
	err = s.Docker.RunConnector(ctx, connectorSpec(a.ID, s.ConnectorImage, tok))
	if err == nil {
		s.log().Info("reconcile: started a missing connector", "container", ConnectorName(a.ID))
	}
	return err
}

func connectorSpec(id uuid.UUID, image string, tok config.Secret) dockerx.ConnectorSpec {
	return dockerx.ConnectorSpec{Name: ConnectorName(id), Image: image, TunnelToken: tok, CfAccountID: id.String()}
}
