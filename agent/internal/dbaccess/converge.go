package dbaccess

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/agent/internal/dbmgr"
	"github.com/ashis05/modulo/contracts"
	"github.com/google/uuid"
)

// execDeadline bounds one admin exec. The database also enforces lock_timeout
// and statement_timeout on its side (dbmgr.AdminExec), so a statement waiting
// on a lock the app holds ends in the backend and not only in the client.
const execDeadline = 45 * time.Second

// exec runs one admin script with a deadline of its own.
func (s *Service) exec(ctx context.Context, row db.Database, script string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, execDeadline)
	defer cancel()
	return s.Exec(ctx, row, script)
}

// execRole runs a script that changes a role (disable, set up, drop). On
// Postgres it runs beside a second admin session that keeps ending whoever holds
// the role row (dbmgr.WithLockHolderHammer), because one pass is not enough
// against sessions that queue up to take the row in turn.
func (s *Service) execRole(ctx context.Context, row db.Database, script string) (string, error) {
	if !s.HammerLocks || contracts.DatabaseKind(row.Kind) != contracts.DatabasePostgres {
		return s.exec(ctx, row, script)
	}
	return dbmgr.WithLockHolderHammer(ctx, func(c context.Context, sc string) (string, error) {
		return s.exec(c, row, sc)
	}, script)
}

// converge brings a database's roles, grants file, gateway and route in line
// with the rows. It is declarative: it reads which windows are open and
// unexpired NOW and makes everything match, so it is correct whatever order the
// open, close and reaper jobs ran in, and running it twice changes nothing.
// The caller holds the access lock.
//
// Order matters, because ending access must never wait on the database:
//  1. cut the gateway: windows that are no longer open leave the grants file
//     (or the whole gateway goes) before any database statement runs;
//  2. make the roles match (ending sessions, disabling, enabling);
//  3. expose the gateway for the windows whose role is enabled;
//  4. cleanup that can wait on locks the app holds (REASSIGN): retryable, and
//     its failure never keeps access open.
func (s *Service) converge(ctx context.Context, row db.Database) error {
	grants, err := s.Q.ListOpenGrantsForDatabase(ctx, row.ID)
	if err != nil {
		return fmt.Errorf("list open windows: %w", err)
	}
	logins, err := s.Q.ListDbLoginsForDatabase(ctx, row.ID)
	if err != nil {
		return fmt.Errorf("list logins: %w", err)
	}
	var errs []error
	if err := s.cutGateway(ctx, row, grants); err != nil {
		errs = append(errs, err)
	}
	res := s.convergeRoles(ctx, row, logins, grants)
	if res.err != nil {
		errs = append(errs, res.err)
	}
	if res.unknown && len(grants) > 0 {
		// The state of the roles could not be read at all. The windows that are
		// still open stay as step 1 left them; nothing new is exposed.
		return errors.Join(errs...)
	}
	usable := grants[:0:0]
	for _, g := range grants {
		if !res.failed[g.LoginID] {
			usable = append(usable, g)
		}
	}
	if err := s.convergeGateway(ctx, row, usable); err != nil {
		errs = append(errs, err)
	}
	if res.cleanup != nil {
		errs = append(errs, res.cleanup)
	}
	return errors.Join(errs...)
}

// cutGateway is the first step of every convergence. With no open window the
// whole gateway goes (route, grants, container). With some, windows that are no
// longer open leave the grants file at once, and windows that are not in the
// file yet are left for step 3, after their role is enabled.
func (s *Service) cutGateway(ctx context.Context, row db.Database, grants []grantRow) error {
	if len(grants) == 0 {
		return s.removeGateway(ctx, row)
	}
	if !s.Files.Exists(row.GatewayLabel) {
		return nil
	}
	body, err := s.Files.ReadGrants(row.GatewayLabel)
	if err != nil {
		return nil // no file: nothing to cut; step 3 writes it
	}
	var doc grantsDoc
	if json.Unmarshal(body, &doc) != nil {
		return s.Files.WriteGrants(row.GatewayLabel, nil) // unreadable: cut everything, step 3 rewrites it
	}
	inFile := map[string]bool{}
	for _, w := range doc.Windows {
		inFile[w.WindowID] = true
	}
	var keep []Grant
	for _, g := range grants {
		if _, ok := NormEmail(g.Email); !ok {
			continue // an address the gateway cannot match safely gets no entry, and must not fail the cut
		}
		if inFile[g.WindowID.String()] {
			keep = append(keep, grantFor(g))
		}
	}
	return s.Files.WriteGrants(row.GatewayLabel, keep)
}

func grantFor(g grantRow) Grant {
	return Grant{WindowID: g.WindowID.String(), Email: g.Email, ExpiresAt: g.ExpiresAt, Access: g.Access}
}

// roleResult is what convergeRoles did.
type roleResult struct {
	// failed holds the logins whose role could not be put in the wanted state.
	failed map[uuid.UUID]bool
	// unknown is true when the roles could not be listed at all.
	unknown bool
	// err is a problem with the roles themselves.
	err error
	// cleanup is a retryable cleanup (REASSIGN) that did not finish. The access
	// it belongs to has already ended.
	cleanup error
}

// convergeRoles makes every ready login's role match: enabled until its window
// ends, or disabled with no sessions. A failed login (its set-up gave up) is
// kept disabled too, so a role that was enabled when it failed does not stay so.
func (s *Service) convergeRoles(ctx context.Context, row db.Database, logins []db.DbLogin, grants []grantRow) roleResult {
	res := roleResult{failed: map[uuid.UUID]bool{}}
	var mine []db.DbLogin
	for _, l := range logins {
		if l.Status == string(contracts.DbLoginReady) || l.Status == string(contracts.DbLoginFailed) {
			mine = append(mine, l)
		}
	}
	if len(mine) == 0 {
		return res
	}
	open := map[uuid.UUID]grantRow{}
	for _, g := range grants {
		open[g.LoginID] = g
	}
	if err := s.requireRunning(ctx, row); err != nil {
		res.err, res.unknown = err, true
		return res
	}
	switch contracts.DatabaseKind(row.Kind) {
	case contracts.DatabasePostgres:
		s.convergePostgres(ctx, row, mine, open, &res)
	case contracts.DatabaseRedis:
		s.convergeRedis(ctx, row, mine, open, &res)
	default:
		res.err, res.unknown = fmt.Errorf("unknown database kind %q", row.Kind), true
	}
	return res
}

func (s *Service) convergePostgres(ctx context.Context, row db.Database, mine []db.DbLogin, open map[uuid.UUID]grantRow, res *roleResult) {
	out, err := s.exec(ctx, row, postgresListScript())
	if err != nil {
		res.err, res.unknown = fmt.Errorf("list roles: %w", err), true
		return
	}
	roles, err := parsePostgresRoles(out)
	if err != nil {
		res.err, res.unknown = err, true
		return
	}
	byName := map[string]pgRole{}
	for _, r := range roles {
		byName[r.Name] = r
	}
	var errs, cleanup []error
	for _, l := range mine {
		r, exists := byName[l.RoleName]
		g, isOpen := open[l.ID]
		if l.Status == string(contracts.DbLoginFailed) {
			// Never create a role for a login whose set-up failed; only make sure
			// one that exists cannot be used.
			if exists && (r.CanLogin || r.Sessions > 0) {
				if err := s.endAccessPostgres(ctx, row, l.RoleName); err != nil {
					errs = append(errs, err)
				}
			}
			continue
		}
		if !exists && s.teardownMode {
			continue // nothing to take down, and teardown never creates
		}
		if !exists {
			// The role is gone (a restored volume, a crash mid-remove): recreate it, disabled.
			if err := s.applyLogin(ctx, row, l); err != nil {
				errs = append(errs, fmt.Errorf("recreate role: %w", err))
				res.failed[l.ID] = true
				continue
			}
			r = pgRole{Name: l.RoleName}
		}
		if isOpen {
			if r.CanLogin && r.ValidUntil == pgTime(g.ExpiresAt) {
				continue
			}
			script, err := postgresEnableScript(l.RoleName, g.ExpiresAt)
			if err != nil {
				errs = append(errs, err)
				res.failed[l.ID] = true
				continue
			}
			if _, err := s.exec(ctx, row, script); err != nil {
				errs = append(errs, fmt.Errorf("enable role: %w", err))
				res.failed[l.ID] = true
			}
			continue
		}
		if r.CanLogin || r.Sessions > 0 {
			if err := s.endAccessPostgres(ctx, row, l.RoleName); err != nil {
				errs = append(errs, err)
				continue
			}
		}
		if r.Owns > 0 || (r.CanLogin && l.Access == string(contracts.DbAccessWrite)) {
			if err := s.reassignPostgres(ctx, row, l.RoleName); err != nil {
				cleanup = append(cleanup, err)
			}
		}
	}
	res.err = errors.Join(errs...)
	res.cleanup = errors.Join(cleanup...)
}

// endAccessPostgres ends a login's access, repeating until no session remains:
// terminate, NOLOGIN, terminate (postgresEndAccessScript). A round that fails
// (a lock timeout) is simply tried again, since the first statement of the
// next round ends whatever holds the lock.
func (s *Service) endAccessPostgres(ctx context.Context, row db.Database, role string) error {
	script, err := postgresEndAccessScript(role)
	if err != nil {
		return err
	}
	check, err := postgresSessionsScript(role)
	if err != nil {
		return err
	}
	var last error
	for i := 0; i < 15; i++ {
		if ctx.Err() != nil {
			break
		}
		if _, err := s.execRole(ctx, row, script); err != nil {
			last = fmt.Errorf("disable role: %w", err)
			s.sleep(200 * time.Millisecond)
			continue
		}
		out, err := s.exec(ctx, row, check)
		if err != nil {
			last = fmt.Errorf("count sessions: %w", err)
			s.sleep(200 * time.Millisecond)
			continue
		}
		if n, ok := lastInt(out); ok && n == 0 {
			return nil
		}
		last = errors.New("sessions of a disabled role did not end")
		s.sleep(200 * time.Millisecond)
	}
	if last == nil {
		last = ctx.Err()
	}
	return last
}

// reassignPostgres is the retryable cleanup after a write login's access ended:
// hand what it created to app.
func (s *Service) reassignPostgres(ctx context.Context, row db.Database, role string) error {
	script, err := postgresReassignScript(role)
	if err != nil {
		return err
	}
	if _, err := s.exec(ctx, row, script); err != nil {
		return fmt.Errorf("hand the login's objects to app (retried later): %w", err)
	}
	return nil
}

func (s *Service) convergeRedis(ctx context.Context, row db.Database, mine []db.DbLogin, open map[uuid.UUID]grantRow, res *roleResult) {
	out, err := s.exec(ctx, row, "ACL LIST\n")
	if err != nil {
		res.err, res.unknown = fmt.Errorf("list users: %w", err), true
		return
	}
	byName := map[string]redisUser{}
	for _, u := range parseACLList(out) {
		byName[u.Name] = u
	}
	var errs []error
	for _, l := range mine {
		_, isOpen := open[l.ID]
		u, exists := byName[l.RoleName]
		if !exists && s.teardownMode {
			continue
		}
		if l.Status == string(contracts.DbLoginFailed) {
			if exists && u.On && ValidRole(l.RoleName) {
				if _, err := s.exec(ctx, row, "ACL SETUSER "+l.RoleName+" off\n"); err != nil {
					errs = append(errs, fmt.Errorf("disable redis user: %w", err))
					continue
				}
			}
			if exists {
				if err := s.killRedisClients(ctx, row, l.RoleName); err != nil {
					errs = append(errs, err)
				}
			}
			continue
		}
		if !exists || u.On != isOpen {
			// The user is missing (Redis restarted: ACL users are runtime only) or in the wrong state.
			if err := s.setRedisUser(ctx, row, l, isOpen); err != nil {
				errs = append(errs, err)
				res.failed[l.ID] = true
				continue
			}
		}
		if !isOpen {
			// ACL SETUSER off does not end live connections.
			if err := s.killRedisClients(ctx, row, l.RoleName); err != nil {
				errs = append(errs, err)
			}
		}
	}
	res.err = errors.Join(errs...)
}

func (s *Service) setRedisUser(ctx context.Context, row db.Database, l db.DbLogin, on bool) error {
	if s.Sealer == nil || l.SealedVerifier == nil {
		return errors.New("no verifier to recreate the Redis user from")
	}
	v, err := s.Sealer.OpenSealed(l.SealedVerifier, l.KeyID.String)
	if err != nil {
		return errors.New("the sealed verifier could not be opened")
	}
	script, err := redisSetUser(l.RoleName, v.Value(), l.Access == string(contracts.DbAccessWrite), on)
	if err != nil {
		return err
	}
	if _, err := s.exec(ctx, row, script); err != nil {
		return fmt.Errorf("set redis user: %w", err)
	}
	return nil
}

func (s *Service) killRedisClients(ctx context.Context, row db.Database, role string) error {
	if !ValidRole(role) {
		return errors.New("bad role name")
	}
	for i := 0; i < 10; i++ {
		out, err := s.exec(ctx, row, "CLIENT KILL USER "+role+"\n")
		if err != nil {
			return fmt.Errorf("kill redis clients: %w", err)
		}
		if n, ok := lastInt(out); ok && n == 0 {
			return nil
		}
		s.sleep(100 * time.Millisecond)
	}
	return errors.New("redis clients of a disabled user did not end")
}

// lastInt reads the last integer on the last non-empty line ("0", "(integer) 3").
func lastInt(out string) (int, bool) {
	lines := strings.Split(strings.TrimSpace(out), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		f := strings.Fields(lines[i])
		if len(f) == 0 {
			continue
		}
		n, err := strconv.Atoi(f[len(f)-1])
		return n, err == nil
	}
	return 0, false
}

// endSessions ends every live session of a login role without changing whether
// it may log in (a replaced window's sessions, before the new window starts; a
// regenerated password's old sessions).
func (s *Service) endSessions(ctx context.Context, row db.Database, role string) error {
	if !ValidRole(role) {
		return errors.New("bad role name")
	}
	if err := s.requireRunning(ctx, row); err != nil {
		return err
	}
	switch contracts.DatabaseKind(row.Kind) {
	case contracts.DatabasePostgres:
		kill, err := postgresEndSessionsScript(role)
		if err != nil {
			return err
		}
		check, _ := postgresSessionsScript(role)
		for i := 0; i < 15; i++ {
			if _, err := s.exec(ctx, row, kill); err != nil {
				return fmt.Errorf("end sessions: %w", err)
			}
			out, err := s.exec(ctx, row, check)
			if err != nil {
				return fmt.Errorf("count sessions: %w", err)
			}
			if n, ok := lastInt(out); ok && n == 0 {
				return nil
			}
			s.sleep(200 * time.Millisecond)
		}
		return errors.New("sessions did not end")
	case contracts.DatabaseRedis:
		out, err := s.exec(ctx, row, "ACL LIST\n")
		if err != nil {
			return fmt.Errorf("list users: %w", err)
		}
		for _, u := range parseACLList(out) {
			if u.Name == role {
				return s.killRedisClients(ctx, row, role)
			}
		}
	}
	return nil
}

// sweepOrphans drops every ix_* role or user that no pending or ready login
// owns. The match is the strict pattern, so app, modulo_ro, modulo_rw, modulo_admin,
// default and every other name are never listed, let alone dropped. The caller
// holds the access lock, so no login job is half done.
func (s *Service) sweepOrphans(ctx context.Context, row db.Database) error {
	logins, err := s.Q.ListLiveDbLoginsForDatabase(ctx, row.ID)
	if err != nil {
		return fmt.Errorf("list logins: %w", err)
	}
	keep := map[string]bool{}
	for _, l := range logins {
		keep[l.RoleName] = true
	}
	if err := s.requireRunning(ctx, row); err != nil {
		return err
	}
	var names []string
	switch contracts.DatabaseKind(row.Kind) {
	case contracts.DatabasePostgres:
		out, err := s.exec(ctx, row, postgresListScript())
		if err != nil {
			return fmt.Errorf("list roles: %w", err)
		}
		roles, err := parsePostgresRoles(out)
		if err != nil {
			return err
		}
		for _, r := range roles {
			names = append(names, r.Name)
		}
	case contracts.DatabaseRedis:
		out, err := s.exec(ctx, row, "ACL LIST\n")
		if err != nil {
			return fmt.Errorf("list users: %w", err)
		}
		for _, u := range parseACLList(out) {
			names = append(names, u.Name)
		}
	}
	var errs []error
	for _, n := range names {
		if keep[n] || !ValidRole(n) {
			continue
		}
		// Sessions first: dropping the role does not end a session that is already
		// open, and it would go on running as app. If access cannot be ended, the
		// role is left in place for the next pass.
		if err := s.endAccess(ctx, row, n); err != nil {
			errs = append(errs, fmt.Errorf("end access of an orphan role (not dropped): %w", err))
			continue
		}
		if err := s.dropRole(ctx, row, n); err != nil {
			errs = append(errs, fmt.Errorf("drop orphan role: %w", err))
			continue
		}
		s.log().Info("dropped an orphan desktop login role", "database_id", row.ID, "role_name", n)
		if err := s.audit(ctx, uuidNull(), row, auditLoginRemoved, map[string]any{"role_name": n, "reason": string(contracts.DbRevokedOrphanSweep)}); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}
