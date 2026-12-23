package dbaccess

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ashis05/modulo/agent/internal/authz"
	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/agent/internal/deps"
	"github.com/ashis05/modulo/agent/internal/dockerx"
	"github.com/ashis05/modulo/agent/internal/keylock"
	"github.com/ashis05/modulo/agent/internal/queue"
	"github.com/ashis05/modulo/agent/internal/routes"
	"github.com/ashis05/modulo/contracts"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Timings. Worst-case exposure while the agent is down is the remaining window
// time, which is why a window is at most 24 hours.
const (
	ReapEvery  = 30 * time.Second
	SweepEvery = 10 * time.Minute

	// dbPassDeadline bounds the whole pass over one database, and
	// removeDeadline one login removal, so a database that hangs (a lock the app
	// holds, a stuck container) costs its own pass and never another database's.
	dbPassDeadline = 3 * time.Minute
	removeDeadline = 2 * time.Minute
	// passParallel is how many databases one pass works on at once.
	passParallel = 4
	// passWait is how long a pass waits for its databases before it returns and
	// leaves the slow ones to finish under their own deadlines. The next pass
	// skips a database that is still busy (its lock is held), so a database that
	// hangs delays nobody and the others are served on time.
)

var passWait = 20 * time.Second

// waitBounded waits for wg for at most d and reports whether it finished.
func waitBounded(wg *sync.WaitGroup, d time.Duration) bool {
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-done:
		return true
	case <-t.C:
		return false
	}
}

// StartReaper runs one pass now and then every ReapEvery until ctx ends: close
// expired windows, remove the logins of users who lost their role or were
// blocked, restore runtime-only Redis users, disable stray enabled roles,
// recreate gateways and files, refresh the Access certs, and every SweepEvery
// drop orphan ix_* roles. It runs inside the agent (no job rows every 30 s) and
// does nothing at all unless desktop access is configured.
func StartReaper(ctx context.Context, d deps.Deps) {
	s := New(d)
	if s.configured() != nil {
		s.teardownLoop(ctx)
		return
	}
	t := time.NewTicker(ReapEvery)
	defer t.Stop()
	var lastSweep time.Time
	for {
		sweep := time.Since(lastSweep) >= SweepEvery
		if err := s.pass(ctx, sweep); errors.Is(err, errPassRunning) {
			s.log().Info("desktop access pass skipped: another one is running")
		} else if err != nil && ctx.Err() == nil {
			s.log().Error("desktop access pass failed", "err", err)
		} else if sweep && !sweepMissed.Load() {
			lastSweep = time.Now()
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// Reconcile is the desktop hook of the reconcile job: the same pass, with the
// orphan sweep always on.
func Reconcile(ctx context.Context, d deps.Deps) error {
	s := New(d)
	if s.configured() != nil {
		return s.teardown(ctx, true) // desktop access is off: take down only what is left over
	}
	if err := s.pass(ctx, true); !errors.Is(err, errPassRunning) {
		return err
	}
	return nil
}

// HandleReap is db_access_reap (a system job nobody has to queue).
func (s *Service) HandleReap(ctx context.Context, job db.Job) error {
	if err := s.configured(); err != nil {
		return queue.Permanent(err)
	}
	if err := s.pass(ctx, false); !errors.Is(err, errPassRunning) {
		return err
	}
	return nil
}

var passRunning sync.Mutex

// sweepMissed is set when a sweep pass skipped a database (busy with a job, or
// still running after passWait), so the caller does not count it as done.
var sweepMissed atomic.Bool

// errPassRunning is returned by pass when another pass is already running.
var errPassRunning = errors.New("a desktop access pass is already running")

// pass is one reaper pass. A problem with one database is logged and does not
// stop the others; the errors come back joined.
func (s *Service) pass(ctx context.Context, sweep bool) error {
	// One pass at a time in this process: the ticker, the reaper job and the
	// reconcile job would otherwise run the same work side by side.
	if !passRunning.TryLock() {
		return errPassRunning
	}
	defer passRunning.Unlock()
	if sweep {
		sweepMissed.Store(false)
	}
	var errs []error
	// The certs first: a gateway made below needs them.
	if s.Certs != nil && s.Certs.Age() >= time.Hour {
		if _, err := s.Certs.Refresh(ctx); err != nil {
			errs = append(errs, err)
		} else if err := s.pushCerts(ctx); err != nil {
			errs = append(errs, err)
		}
	}
	// 1. Windows whose time is up.
	due, err := s.Q.ExpireDbWindowsDue(ctx)
	if err != nil {
		return errors.Join(append(errs, fmt.Errorf("expire windows: %w", err))...)
	}
	expired := map[uuid.UUID][]db.ExpireDbWindowsDueRow{}
	for _, w := range due {
		expired[w.DatabaseID] = append(expired[w.DatabaseID], w)
	}
	// 2. Logins whose user no longer qualifies.
	if err := s.evaluateLogins(ctx); err != nil {
		errs = append(errs, err)
	}
	// 3. Every database that has desktop rows or a gateway.
	labels, err := s.Q.ListDatabaseGatewayLabels(ctx)
	if err != nil {
		return errors.Join(append(errs, fmt.Errorf("list databases: %w", err))...)
	}
	withAccess, err := s.Q.ListDatabaseIDsWithLiveAccess(ctx)
	if err != nil {
		return errors.Join(append(errs, fmt.Errorf("list access: %w", err))...)
	}
	need := map[uuid.UUID]bool{}
	for _, id := range withAccess {
		need[id] = true
	}
	for id := range expired {
		need[id] = true
	}
	pendingMu.Lock()
	for id := range pendingExpired {
		need[id] = true
	}
	pendingMu.Unlock()
	gateways, _ := s.Docker.ListByLabel(ctx, map[string]string{contracts.LabelKind: KindGateway})
	for _, g := range gateways {
		if id, err := uuid.Parse(contracts.LabelValueOf(g.Labels, LabelGateway)); err == nil {
			need[id] = true
		}
	}
	known := map[uuid.UUID]bool{}
	knownLabel := map[string]bool{}
	var (
		wg   sync.WaitGroup
		emu  sync.Mutex
		slot = make(chan struct{}, passParallel)
	)
	for _, l := range labels {
		known[l.ID] = true
		knownLabel[l.GatewayLabel] = true
		if l.Status != string(contracts.DatabaseReady) && l.Status != string(contracts.DatabaseError) {
			continue // creating, restarting or deleting: other jobs own it
		}
		if !need[l.ID] && !sweep {
			continue
		}
		// One goroutine and one deadline per database: a database that hangs
		// holds up only itself.
		wg.Add(1)
		go func(id uuid.UUID, exp []db.ExpireDbWindowsDueRow) {
			defer wg.Done()
			slot <- struct{}{} // taken here, not before the goroutine: a stuck database never holds up the launching
			defer func() { <-slot }()
			pctx, cancel := context.WithTimeout(ctx, dbPassDeadline)
			defer cancel()
			if err := s.passOne(pctx, id, exp, sweep); err != nil {
				s.log().Error("desktop access pass failed for a database", "database_id", id, "err", err)
				emu.Lock()
				errs = append(errs, fmt.Errorf("database %s: %w", id, err))
				emu.Unlock()
			}
		}(l.ID, expired[l.ID])
	}
	if !waitBounded(&wg, passWait) {
		if sweep {
			sweepMissed.Store(true)
		}
		s.log().Info("desktop access pass: some databases are still busy; the next pass skips them while they are")
	}
	// 4. Leftovers whose database is gone.
	if err := s.removeStray(ctx, known, knownLabel, gateways); err != nil {
		emu.Lock()
		errs = append(errs, err)
		emu.Unlock()
	}
	emu.Lock()
	defer emu.Unlock()
	return errors.Join(errs...)
}

// pendingExpired holds the windows that expired while their database was busy:
// their rows are closed already, and the audit entry waits for the next pass.
var (
	pendingMu      sync.Mutex
	pendingExpired = map[uuid.UUID][]db.ExpireDbWindowsDueRow{}
)

func stashExpired(id uuid.UUID, rows []db.ExpireDbWindowsDueRow) {
	if len(rows) == 0 {
		return
	}
	pendingMu.Lock()
	pendingExpired[id] = append(pendingExpired[id], rows...)
	pendingMu.Unlock()
}

func takeExpired(id uuid.UUID) []db.ExpireDbWindowsDueRow {
	pendingMu.Lock()
	defer pendingMu.Unlock()
	rows := pendingExpired[id]
	delete(pendingExpired, id)
	return rows
}

func (s *Service) passOne(ctx context.Context, id uuid.UUID, expired []db.ExpireDbWindowsDueRow, sweep bool) error {
	ctx, unlock, err := s.tryLockDatabase(ctx, id)
	if errors.Is(err, errDBBusy) {
		stashExpired(id, expired)
		if sweep {
			sweepMissed.Store(true)
		}
		s.log().Info("reaper: a database is busy with a job, skipped this pass", "database_id", id)
		return nil
	}
	if err != nil {
		stashExpired(id, expired) // the audit rows of closed windows wait for the next pass
		if sweep {
			sweepMissed.Store(true)
		}
		return fmt.Errorf("lock: %w", err)
	}
	expired = append(takeExpired(id), expired...)
	defer unlock()
	// Whatever audit row is not written below is kept for the next pass.
	keep := expired
	defer func() { stashExpired(id, keep) }()
	row, found, err := s.loadDatabase(ctx, id)
	if err != nil {
		return err
	}
	if !found {
		keep = nil
		return nil
	}
	if row.Status != string(contracts.DatabaseReady) && row.Status != string(contracts.DatabaseError) {
		keep = nil
		return nil
	}
	var errs []error
	if err := s.converge(ctx, row); err != nil && !errors.Is(err, errDBNotRunning) {
		errs = append(errs, err)
	} else if err == nil {
		keep = nil
		for _, w := range expired {
			if err := s.auditWindowOnce(ctx, uuid.NullUUID{}, row, auditWindowClose, w.ID, map[string]any{
				"login_id": w.LoginID.String(), "reason": string(contracts.DbClosedExpired),
			}); err != nil {
				errs = append(errs, err)
				keep = append(keep, w)
			}
		}
	}
	if sweep {
		if err := s.sweepOrphans(ctx, row); err != nil && !errors.Is(err, errDBNotRunning) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// evaluateLogins removes every login whose user no longer holds the role it
// needs (a write login of a user now only a developer; a developer who lost the
// project) or who is blocked. It uses the same authz table as the job
// handlers, and the same allow and block rules as the panel's sign-in gate.
func (s *Service) evaluateLogins(ctx context.Context) error {
	logins, err := s.Q.ListLiveDbLogins(ctx)
	if err != nil {
		return fmt.Errorf("list logins: %w", err)
	}
	byDB := map[uuid.UUID][]db.DbLogin{}
	for _, l := range logins {
		byDB[l.DatabaseID] = append(byDB[l.DatabaseID], l)
	}
	var (
		wg   sync.WaitGroup
		emu  sync.Mutex
		errs []error
		slot = make(chan struct{}, passParallel)
	)
	add := func(err error) {
		emu.Lock()
		errs = append(errs, err)
		emu.Unlock()
	}
	// Databases run side by side, each login with a deadline of its own, so a
	// database that hangs delays only its own logins.
	for _, group := range byDB {
		wg.Add(1)
		go func(group []db.DbLogin) {
			defer wg.Done()
			slot <- struct{}{}
			defer func() { <-slot }()
			for _, l := range group {
				if ctx.Err() != nil {
					add(ctx.Err())
					return
				}
				reason, closed, lost, err := s.loginLost(ctx, l)
				if err != nil {
					add(err)
					continue
				}
				if !lost {
					continue
				}
				rctx, cancel := context.WithTimeout(ctx, removeDeadline)
				err = s.removeLoginLocked(rctx, l, reason, closed)
				cancel()
				if err != nil {
					add(fmt.Errorf("remove login: %w", err))
				}
			}
		}(group)
	}
	waitBounded(&wg, passWait) // a slow database is left to finish; the pass goes on
	emu.Lock()
	defer emu.Unlock()
	return errors.Join(errs...)
}

func (s *Service) loginLost(ctx context.Context, l db.DbLogin) (contracts.DbLoginRevokedReason, contracts.DbWindowClosedReason, bool, error) {
	access, err := authz.CheckSignIn(ctx, s.Q, l.UserID)
	if err != nil {
		return "", "", false, err
	}
	if access != authz.AccessAllowed {
		return contracts.DbRevokedBlocked, contracts.DbClosedBlocked, true, nil
	}
	role, admin, err := s.roleOf(ctx, l.ProjectID, l.UserID)
	if err != nil {
		return "", "", false, err
	}
	need := "database.connect_read"
	if l.Access == string(contracts.DbAccessWrite) {
		need = "database.connect_write"
	}
	if !authz.Allowed(role, admin, need) || !authz.Allowed(role, admin, "database.connect_read") {
		return contracts.DbRevokedRoleLost, contracts.DbClosedRoleLost, true, nil
	}
	return "", "", false, nil
}

func (s *Service) removeLoginLocked(ctx context.Context, l db.DbLogin, reason contracts.DbLoginRevokedReason, closed contracts.DbWindowClosedReason) error {
	ctx, unlock, err := s.tryLockDatabase(ctx, l.DatabaseID)
	if errors.Is(err, errDBBusy) {
		s.log().Info("reaper: a database is busy with a job, login removal skipped this pass", "login_id", l.ID)
		return nil
	}
	if err != nil {
		return err
	}
	defer unlock()
	cur, err := s.Q.GetDbLogin(ctx, l.ID)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && cur.Status == string(contracts.DbLoginRevoked)) {
		return nil
	}
	if err != nil {
		return err
	}
	row, found, err := s.loadDatabase(ctx, l.DatabaseID)
	if err != nil || !found {
		return err
	}
	if row.Status == string(contracts.DatabaseDeleting) {
		return nil // RevokeAllForDatabase is on it
	}
	err = s.removeLogin(ctx, row, cur, reason, closed, uuid.NullUUID{}, false)
	if errors.Is(err, errDBNotRunning) {
		return nil // nobody can connect to a stopped database; retried next pass
	}
	return err
}

// removeStray removes gateway containers, route files and grants directories
// that belong to no database row (the row was deleted, or a delete half-ran).
func (s *Service) removeStray(ctx context.Context, known map[uuid.UUID]bool, knownLabel map[string]bool, gateways []dockerx.ContainerInfo) error {
	// What exists on disk and in Docker is listed FIRST and the database rows are
	// read again AFTER: a database opened since the pass began has a row by then,
	// so its route, files and gateway are never taken for leftovers.
	var routeList []routes.GatewayRoute
	if s.Routes != nil {
		if rs, err := s.Routes.List(ctx); err == nil {
			routeList = rs
		}
	}
	dirs, dirErr := s.Files.Labels()
	fresh, err := s.Q.ListDatabaseGatewayLabels(ctx)
	if err != nil {
		return fmt.Errorf("re-read databases before cleaning leftovers: %w", err)
	}
	k := map[uuid.UUID]bool{}
	kl := map[string]bool{}
	for id := range known {
		k[id] = true
	}
	for l := range knownLabel {
		kl[l] = true
	}
	for _, l := range fresh {
		k[l.ID] = true
		kl[l.GatewayLabel] = true
	}
	var errs []error
	for _, g := range gateways {
		id, err := uuid.Parse(contracts.LabelValueOf(g.Labels, LabelGateway))
		if err != nil || !k[id] {
			if err := s.Docker.RemoveKeepVolumes(ctx, g.Name); err != nil {
				errs = append(errs, fmt.Errorf("remove stray gateway: %w", err))
			}
		}
	}
	for _, r := range routeList {
		if !kl[r.Label] {
			if err := s.Routes.Delete(ctx, r.Label); err != nil {
				errs = append(errs, err)
			}
		}
	}
	if dirErr == nil {
		for _, l := range dirs {
			if !kl[l] {
				if err := s.Files.Delete(l); err != nil {
					errs = append(errs, err)
				}
			}
		}
	}
	return errors.Join(errs...)
}

// pushCerts copies the fresh certs into every existing gateway directory.
func (s *Service) pushCerts(ctx context.Context) error {
	body := s.Certs.Current()
	labels, err := s.Files.Labels()
	if err != nil || body == nil {
		return err
	}
	var errs []error
	for _, l := range labels {
		if err := s.Files.WriteCerts(l, body); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// poolLocker is the per-key lock of keylock: a Postgres advisory lock behind an
// in-process queue, so a waiting job holds no pool connection.
type poolLocker struct{ pool *pgxpool.Pool }

func (l poolLocker) Lock(ctx context.Context, key string) (func(), error) {
	_, u, err := keylock.Lock(ctx, l.pool, key)
	return u, err
}

func (l poolLocker) LockCtx(ctx context.Context, key string) (context.Context, func(), error) {
	return keylock.Lock(ctx, l.pool, key)
}

func (l poolLocker) TryLockCtx(ctx context.Context, key string) (context.Context, func(), bool, error) {
	return keylock.TryLock(ctx, l.pool, key)
}
