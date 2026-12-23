package dbaccess

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/contracts"
	"github.com/google/uuid"
)

// While desktop access is not configured (DBGATE_IMAGE or ACCESS_* is empty) the
// agent must be inert: the reaper does nothing, the jobs refuse. One exception:
// access that was granted BEFORE someone switched the feature off must not
// outlive the switch. A gateway, its route, an open window, or an enabled login
// role would otherwise stay usable until expires_at (up to 24 hours) with no
// reaper to end it. teardown finds exactly those leftovers and takes them down;
// with none it touches nothing, not even a database.

// teardownLoop runs teardown now, then every ReapEvery (the cheap checks) and,
// every SweepEvery, the deeper one that looks at login roles.
func (s *Service) teardownLoop(ctx context.Context) {
	t := time.NewTicker(ReapEvery)
	defer t.Stop()
	var lastDeep time.Time
	for {
		deep := time.Since(lastDeep) >= SweepEvery
		if err := s.teardown(ctx, deep); err != nil && ctx.Err() == nil {
			s.log().Error("desktop access teardown failed", "err", err)
		} else if deep {
			lastDeep = time.Now()
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// teardown takes down what a switched-off feature left behind: open windows,
// gateway containers, dbg-* routes, and (when deep) enabled LOGIN ix_ roles of
// known logins. It never creates anything, and it does nothing when there is
// nothing left over.
func (s *Service) teardown(ctx context.Context, deep bool) error {
	if s.Q == nil || s.Docker == nil {
		return nil
	}
	t := *s
	t.teardownMode = true
	return t.teardownPass(ctx, deep)
}

func (s *Service) teardownPass(ctx context.Context, deep bool) error {
	labels, err := s.Q.ListDatabaseGatewayLabels(ctx)
	if err != nil {
		return fmt.Errorf("list databases: %w", err)
	}
	known := map[uuid.UUID]bool{}
	knownLabel := map[string]bool{}
	byLabel := map[string]uuid.UUID{}
	for _, l := range labels {
		known[l.ID] = true
		knownLabel[l.GatewayLabel] = true
		byLabel[l.GatewayLabel] = l.ID
	}
	need := map[uuid.UUID]bool{}
	live, err := s.Q.ListDatabaseIDsWithLiveWindows(ctx)
	if err != nil {
		return fmt.Errorf("list windows: %w", err)
	}
	for _, id := range live {
		need[id] = true
	}
	gateways, err := s.Docker.ListByLabel(ctx, map[string]string{contracts.LabelKind: KindGateway})
	if err != nil {
		return fmt.Errorf("list gateways: %w", err)
	}
	for _, g := range gateways {
		if id, err := uuid.Parse(contracts.LabelValueOf(g.Labels, LabelGateway)); err == nil {
			need[id] = true
		}
	}
	strayRoutes := false
	if s.Routes != nil {
		rs, err := s.Routes.List(ctx)
		if err != nil {
			return fmt.Errorf("list routes: %w", err)
		}
		for _, r := range rs {
			if id, ok := byLabel[r.Label]; ok {
				need[id] = true
			} else {
				strayRoutes = true
			}
		}
	}
	strayFiles := false
	if dirs, err := s.Files.Labels(); err == nil {
		for _, l := range dirs {
			if id, ok := byLabel[l]; ok {
				need[id] = true
			} else {
				strayFiles = true
			}
		}
	}
	if deep {
		ids, err := s.Q.ListDatabaseIDsWithLiveAccess(ctx)
		if err != nil {
			return fmt.Errorf("list access: %w", err)
		}
		for _, id := range ids {
			need[id] = true
		}
	}
	var errs []error
	for id := range need {
		if !known[id] {
			continue // a leftover of a database that is gone: removeStray below
		}
		if err := s.teardownOne(ctx, id, deep); err != nil {
			errs = append(errs, fmt.Errorf("database %s: %w", id, err))
		}
	}
	strayGateway := false
	for _, g := range gateways {
		if id, err := uuid.Parse(contracts.LabelValueOf(g.Labels, LabelGateway)); err != nil || !known[id] {
			strayGateway = true
		}
	}
	if strayGateway || strayRoutes || strayFiles {
		if err := s.removeStray(ctx, known, knownLabel, gateways); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// teardownOne closes the database's windows and converges it with none open:
// the gateway, route and files go first, then every login role is disabled with
// its sessions ended. A database that is not running has nothing to disable.
func (s *Service) teardownOne(ctx context.Context, id uuid.UUID, deep bool) error {
	pctx, cancel := context.WithTimeout(ctx, dbPassDeadline)
	defer cancel()
	pctx, unlock, err := s.tryLockDatabase(pctx, id)
	if errors.Is(err, errDBBusy) {
		return nil // a job is working on it; the next pass looks again
	}
	if err != nil {
		return fmt.Errorf("lock: %w", err)
	}
	defer unlock()
	row, found, err := s.loadDatabase(pctx, id)
	if err != nil || !found {
		return err
	}
	closed, err := s.Q.CloseLiveWindowsForDatabase(pctx, db.CloseLiveWindowsForDatabaseParams{DatabaseID: id, Reason: string(contracts.DbClosedAdmin)})
	if err != nil {
		return fmt.Errorf("close windows: %w", err)
	}
	for _, w := range closed {
		if err := s.auditWindowOnce(pctx, uuid.NullUUID{}, row, auditWindowClose, w.ID, map[string]any{
			"login_id": w.LoginID.String(), "reason": string(contracts.DbClosedAdmin), "cause": "desktop_access_off",
		}); err != nil {
			return err
		}
	}
	if err := s.converge(pctx, row); err != nil && !errors.Is(err, errDBNotRunning) {
		return err
	}
	return nil
}
