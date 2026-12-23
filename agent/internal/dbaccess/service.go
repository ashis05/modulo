package dbaccess

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/ashis05/modulo/agent/internal/authz"
	"github.com/ashis05/modulo/agent/internal/config"
	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/agent/internal/dbmgr"
	"github.com/ashis05/modulo/agent/internal/deploy"
	"github.com/ashis05/modulo/agent/internal/deps"
	"github.com/ashis05/modulo/agent/internal/dockerx"
	"github.com/ashis05/modulo/agent/internal/keylock"
	"github.com/ashis05/modulo/agent/internal/queue"
	"github.com/ashis05/modulo/agent/internal/routes"
	"github.com/ashis05/modulo/agent/internal/secrets"
	"github.com/ashis05/modulo/contracts"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

// GrantsDir is where the agent sees the grants volume (deploy/compose.yml mounts
// modulo-dbgate-grants here). Each gateway mounts its own subpath read-only.
const GrantsDir = "/var/lib/modulo/dbgate"

// GrantsVolume is the named volume the gateways mount a subpath of.
const GrantsVolume = "modulo-dbgate-grants"

// ErrNotConfigured is the one fixed error every desktop job fails with when the
// gateway image or an ACCESS_* setting is missing. Nothing else about the agent
// changes in that case.
var ErrNotConfigured = errors.New("Desktop access is not configured on this server (DBGATE_IMAGE, ACCESS_TEAM_DOMAIN and ACCESS_AUD are required).")

// Fixed texts stored in the error column of a login or window row. They never
// carry error text from Docker or the database.
const (
	msgNotConfigured = "Desktop access is not configured on this server."
	msgBadVerifier   = "The login could not be set up: the password verifier is not valid. Generate a new password."
	msgForbidden     = "You no longer have the role this access needs."
	msgSetupFailed   = "The login could not be set up. Try again."
	msgOpenFailed    = "The access window could not be opened. Try again."
	msgGuard         = "The database is over its disk quota and read-only. Write access is off until it is below the quota."
	msgGone          = "The database or the login is gone."
	msgBadEmail      = "Your account email cannot be used for desktop access (it must be a plain ASCII address)."
	msgUnverified    = "Your account email is not verified, so it cannot be used for desktop access."
)

// errDBNotRunning means the database container is not running, so no role can
// be changed. Handlers retry; the reaper skips the database until it is back.
var errDBNotRunning = errors.New("the database container is not running")

// Opener opens a value sealed to the agent's key (*secrets.Service).
type Opener interface {
	OpenSealed(sealed []byte, keyID string) (secrets.Secret, error)
}

// Locker serialises work per database across jobs and agents.
type Locker interface {
	Lock(ctx context.Context, key string) (unlock func(), err error)
}

// ExecFunc runs an admin script in the database container (dbmgr.AdminExec).
type ExecFunc func(ctx context.Context, row db.Database, script string) (string, error)

// Service runs the desktop access jobs and the reaper.
type Service struct {
	Q      *db.Queries
	Docker dockerx.Docker
	Sealer Opener
	Locker Locker
	Exec   ExecFunc
	Cfg    config.Config
	Files  Files
	// Volume overrides GrantsVolume (tests only).
	Volume string
	Routes *routes.GatewayWriter
	Certs  *CertFetcher
	// AssignSubnet gives the project its /24 (deploy.AssignSubnet in production).
	AssignSubnet func(ctx context.Context, projectID uuid.UUID) (int, error)
	Now          func() time.Time
	Sleep        func(time.Duration)
	Log          *slog.Logger
	// teardownMode is set for the pass that takes down what a switched-off
	// feature left behind: it disables and removes, and never creates a role.
	teardownMode bool
	// HammerLocks makes role changes run beside a session that keeps ending
	// whoever holds the role row (see execRole). On in production.
	HammerLocks bool
}

// New builds the production service from the agent's dependencies. A
// configuration problem does not fail here: every job reports ErrNotConfigured.
func New(d deps.Deps) *Service {
	s := &Service{
		Q: d.Q, Docker: d.Docker, Cfg: d.Config, Log: d.Log,
		Files: Files{Dir: GrantsDir}, HammerLocks: true,
		Certs: sharedCerts(d.Config.AccessTeamDomain, GrantsDir+"/"+certsFile),
		AssignSubnet: func(ctx context.Context, projectID uuid.UUID) (int, error) {
			return deploy.AssignSubnet(ctx, d.Pool, projectID)
		},
	}
	if d.Secrets != nil {
		s.Sealer = d.Secrets
	}
	if d.Pool != nil {
		s.Locker = poolLocker{pool: d.Pool}
	}
	s.Exec = func(ctx context.Context, row db.Database, script string) (string, error) {
		return dbmgr.AdminExec(ctx, d, row, script)
	}
	if d.Config.TraefikRoutesDir != "" && d.Config.DBGateHostSuffix != "" {
		if w, err := routes.NewGatewayWriter(d.Config.TraefikRoutesDir, d.Config.DBGateHostSuffix); err == nil {
			s.Routes = w
		}
	}
	return s
}

func (s *Service) log() *slog.Logger {
	if s.Log != nil {
		return s.Log
	}
	return slog.Default()
}

func (s *Service) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *Service) sleep(d time.Duration) {
	if s.Sleep != nil {
		s.Sleep(d)
		return
	}
	time.Sleep(d)
}

// configured is the gate every desktop job passes first.
func (s *Service) configured() error {
	if !s.Cfg.DBGateConfigured() || s.Routes == nil || s.Docker == nil || s.Q == nil {
		return ErrNotConfigured
	}
	return nil
}

// Handler returns the queue handler for one desktop job type. It is the only
// thing handlers.go calls, so its lines never change again.
func Handler(d deps.Deps, t contracts.JobType) queue.Handler {
	s := New(d)
	switch t {
	case contracts.JobDbAccessLogin:
		return s.HandleLogin
	case contracts.JobDbAccessOpen:
		return s.HandleOpen
	case contracts.JobDbAccessClose:
		return s.HandleClose
	case contracts.JobDbAccessRemove:
		return s.HandleRemove
	case contracts.JobDbAccessReap:
		return s.HandleReap
	}
	return func(context.Context, db.Job) error {
		return queue.Permanent(fmt.Errorf("dbaccess does not handle %s", t))
	}
}

// MaxConcurrentJobs caps how many db_access jobs run at once in this process.
// A job takes its slot only AFTER it holds its database's lock: one job per
// database at a time, and a stuck database (a lock holder that is waiting on a
// hostile session) can use at most one slot, not all of them. A job that waits
// for the lock or for a slot holds no database connection.
const MaxConcurrentJobs = 3

var jobSlots = make(chan struct{}, MaxConcurrentJobs)

func isLastAttempt(job db.Job) bool { return job.MaxAttempts > 0 && job.Attempts >= job.MaxAttempts }

func text(s string) pgtype.Text { return pgtype.Text{String: s, Valid: s != ""} }

// ---------------------------------------------------------------- authorization

// roleOf is the requester's role in a project and whether they are a platform admin.
func (s *Service) roleOf(ctx context.Context, projectID, userID uuid.UUID) (role string, admin bool, err error) {
	admin, err = s.Q.IsPlatformAdmin(ctx, userID)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", false, nil // the user is gone: no role at all
	}
	if err != nil {
		return "", false, fmt.Errorf("check platform admin: %w", err)
	}
	m, err := s.Q.GetMembershipRole(ctx, db.GetMembershipRoleParams{ProjectID: projectID, UserID: userID})
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return "", admin, nil
	case err != nil:
		return "", false, fmt.Errorf("check membership: %w", err)
	}
	return m.Role, admin, nil
}

// holdsAccess reports whether the user may have a login of this level: connect_read,
// plus connect_write for a write login.
func (s *Service) holdsAccess(ctx context.Context, projectID, userID uuid.UUID, access string) (bool, error) {
	gate, err := authz.CheckSignIn(ctx, s.Q, userID)
	if err != nil {
		return false, err
	}
	if gate != authz.AccessAllowed {
		return false, nil // blocked, or no longer on the allowlist
	}
	role, admin, err := s.roleOf(ctx, projectID, userID)
	if err != nil {
		return false, err
	}
	if !authz.Allowed(role, admin, "database.connect_read") {
		return false, nil
	}
	if access == string(contracts.DbAccessWrite) && !authz.Allowed(role, admin, "database.connect_write") {
		return false, nil
	}
	return true, nil
}

// authorizeUse is the re-check for set-up and open: the requester holds the role
// the login level needs (read from the login row, so the level cannot be
// forged), and database.access_manage when the login is somebody else's.
func (s *Service) authorizeUse(ctx context.Context, job db.Job, projectID, owner uuid.UUID, access string) error {
	if !job.RequestedBy.Valid {
		return queue.Permanent(errors.New("forbidden: desktop access jobs need a requester"))
	}
	if job.ProjectID.Valid && job.ProjectID.UUID != projectID {
		return queue.Permanent(errors.New("forbidden: the job and the login are in different projects"))
	}
	req := job.RequestedBy.UUID
	ok, err := s.holdsAccess(ctx, projectID, req, access)
	if err != nil {
		return err
	}
	if !ok {
		return queue.Permanent(errors.New("forbidden: the requester no longer has the role this access needs"))
	}
	if req != owner {
		role, admin, err := s.roleOf(ctx, projectID, req)
		if err != nil {
			return err
		}
		if !authz.Allowed(role, admin, "database.access_manage") {
			return queue.Permanent(errors.New("forbidden: the login belongs to another user"))
		}
	}
	return nil
}

// authorizeEnd is the check for close and remove. Ending access is always safe,
// so the owner may do it even after losing the role; anyone else needs
// database.access_manage.
func (s *Service) authorizeEnd(ctx context.Context, job db.Job, projectID, owner uuid.UUID) (byOwner bool, err error) {
	if !job.RequestedBy.Valid {
		return false, queue.Permanent(errors.New("forbidden: desktop access jobs need a requester"))
	}
	if job.ProjectID.Valid && job.ProjectID.UUID != projectID {
		return false, queue.Permanent(errors.New("forbidden: the job and the login are in different projects"))
	}
	req := job.RequestedBy.UUID
	if req == owner {
		return true, nil
	}
	role, admin, err := s.roleOf(ctx, projectID, req)
	if err != nil {
		return false, err
	}
	if !authz.Allowed(role, admin, "database.access_manage") {
		return false, queue.Permanent(errors.New("forbidden: the login belongs to another user"))
	}
	return false, nil
}

// ---------------------------------------------------------------- audit

func (s *Service) audit(ctx context.Context, actor uuid.NullUUID, row db.Database, action string, meta map[string]any) error {
	b, _ := json.Marshal(meta)
	return s.Q.InsertAudit(ctx, db.InsertAuditParams{
		ActorID: actor, ProjectID: uuid.NullUUID{UUID: row.ProjectID, Valid: true},
		Action: action, Target: pgtype.Text{String: row.Slug, Valid: true}, Metadata: b,
	})
}

// auditWindowOnce writes a window audit row unless one with the same action
// already exists, so a retried job does not write it twice.
func (s *Service) auditWindowOnce(ctx context.Context, actor uuid.NullUUID, row db.Database, action string, windowID uuid.UUID, meta map[string]any) error {
	n, err := s.Q.CountAuditForWindow(ctx, db.CountAuditForWindowParams{Action: action, WindowID: windowID.String()})
	if err != nil {
		return fmt.Errorf("check audit: %w", err)
	}
	if n > 0 {
		return nil
	}
	meta["window_id"] = windowID.String()
	return s.audit(ctx, actor, row, action, meta)
}

const (
	auditLoginSet     = "database.access.login_set"
	auditWindowOpen   = "database.access.window_open"
	auditWindowClose  = "database.access.window_close"
	auditLoginRemoved = "database.access.login_removed"
	auditFailed       = "database.access.failed"
)

// ---------------------------------------------------------------- loading

// lockDatabase takes the per-database access lock. It is NOT the "database:<id>"
// lock the lifecycle jobs hold: database_delete holds that one while it calls
// RevokeAllForDatabase, which needs this one.
func (s *Service) lockDatabase(ctx context.Context, id uuid.UUID) (context.Context, func(), error) {
	if s.Locker == nil {
		return ctx, func() {}, nil
	}
	for {
		lctx, unlock, err := keylock.Via(ctx, s.Locker, "dbaccess:"+id.String())
		if err != nil {
			return ctx, nil, err
		}
		select {
		case jobSlots <- struct{}{}:
			return lctx, func() {
				<-jobSlots
				unlock()
			}, nil
		default:
		}
		// No slot is free. The database lock is let go while waiting for one: a
		// healthy database whose job merely waits its turn must not look busy to
		// the reaper (which skips a database whose lock is held). Then take the
		// lock again and try for the slot again.
		unlock()
		select {
		case jobSlots <- struct{}{}:
			<-jobSlots
		case <-ctx.Done():
			return ctx, nil, ctx.Err()
		}
	}
}

// errDBBusy is returned by tryLockDatabase when another job holds the database.
var errDBBusy = errors.New("the database is busy with another access job")

// tryLockDatabase is lockDatabase for the reaper: it never waits, so one stuck
// database cannot hold up the others. It takes no job slot (the reaper is not a
// queued job); the per-database lock is what keeps it out of a running job's way.
func (s *Service) tryLockDatabase(ctx context.Context, id uuid.UUID) (context.Context, func(), error) {
	if s.Locker == nil {
		return ctx, func() {}, nil
	}
	lctx, unlock, ok, err := keylock.TryVia(ctx, s.Locker, "dbaccess:"+id.String())
	if err != nil {
		return ctx, nil, err
	}
	if !ok {
		return ctx, nil, errDBBusy
	}
	return lctx, unlock, nil
}

func (s *Service) loadDatabase(ctx context.Context, id uuid.UUID) (db.Database, bool, error) {
	row, err := s.Q.GetDatabase(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return row, false, nil
	}
	if err != nil {
		return row, false, fmt.Errorf("load database: %w", err)
	}
	return row, true, nil
}

func (s *Service) failLogin(ctx context.Context, row db.Database, login db.DbLogin, job db.Job, msg string) {
	bg := context.WithoutCancel(ctx)
	_, _ = s.Q.SetDbLoginStatus(bg, db.SetDbLoginStatusParams{ID: login.ID, Status: string(contracts.DbLoginFailed), Error: text(msg)})
	_ = s.audit(bg, job.RequestedBy, row, auditFailed, map[string]any{
		"login_id": login.ID.String(), "access": login.Access, "role_name": login.RoleName,
	})
}

func (s *Service) failWindow(ctx context.Context, row db.Database, w db.GetDbWindowForAgentRow, job db.Job, msg string) {
	bg := context.WithoutCancel(ctx)
	_, _ = s.Q.CloseDbWindow(bg, db.CloseDbWindowParams{ID: w.WindowID, Status: string(contracts.DbWindowFailed), Error: text(msg)})
	_ = s.audit(bg, job.RequestedBy, row, auditFailed, map[string]any{
		"login_id": w.LoginID.String(), "window_id": w.WindowID.String(), "access": w.Access, "role_name": w.RoleName,
	})
}

// ---------------------------------------------------------------- login set-up

// HandleLogin is db_access_login: create or update the login's role or user, disabled.
func (s *Service) HandleLogin(ctx context.Context, job db.Job) error {
	var p contracts.DbLoginPayload
	if err := json.Unmarshal(job.Payload, &p); err != nil {
		return queue.Permanent(fmt.Errorf("bad db_access_login payload: %w", err))
	}
	id, err := uuid.Parse(p.LoginID)
	if err != nil {
		return queue.Permanent(fmt.Errorf("bad login id in payload: %w", err))
	}
	if err := s.configured(); err != nil {
		if s.Q != nil {
			_, _ = s.Q.SetDbLoginStatus(context.WithoutCancel(ctx), db.SetDbLoginStatusParams{ID: id, Status: string(contracts.DbLoginFailed), Error: text(msgNotConfigured)})
		}
		return queue.Permanent(err)
	}
	login, err := s.Q.GetDbLogin(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("load login: %w", err)
	}
	ctx, unlock, err := s.lockDatabase(ctx, login.DatabaseID)
	if err != nil {
		return fmt.Errorf("lock database: %w", err)
	}
	defer unlock()
	if login, err = s.Q.GetDbLogin(ctx, id); errors.Is(err, pgx.ErrNoRows) {
		return nil
	} else if err != nil {
		return fmt.Errorf("reload login: %w", err)
	}
	if login.Status == string(contracts.DbLoginRevoked) {
		return nil
	}
	row, found, err := s.loadDatabase(ctx, login.DatabaseID)
	if err != nil {
		return err
	}
	if !found {
		return nil
	}
	if err := s.authorizeUse(ctx, job, login.ProjectID, login.UserID, login.Access); err != nil {
		s.failLogin(ctx, row, login, job, msgForbidden)
		return err
	}
	switch row.Status {
	case string(contracts.DatabaseReady):
	case string(contracts.DatabaseDeleting):
		s.failLogin(ctx, row, login, job, msgGone)
		return queue.Permanent(errors.New("the database is being deleted"))
	default:
		if isLastAttempt(job) {
			s.failLogin(ctx, row, login, job, msgSetupFailed)
		}
		return fmt.Errorf("the database is %s, not ready yet", row.Status)
	}
	if login.Access == string(contracts.DbAccessWrite) && row.ReadOnlyGuard {
		s.failLogin(ctx, row, login, job, msgGuard)
		return queue.Permanent(errors.New("a write login is refused while the read-only guard is on"))
	}
	if err := s.setUpLogin(ctx, row, login, job.RequestedBy); err != nil {
		var ve *verifierError
		if errors.As(err, &ve) {
			s.failLogin(ctx, row, login, job, msgBadVerifier)
			return queue.Permanent(errors.New("the login verifier is not valid"))
		}
		if ctx.Err() == nil && (isLastAttempt(job) || queue.IsPermanent(err)) {
			s.failLogin(ctx, row, login, job, msgSetupFailed)
		}
		s.log().Error("db_access_login failed", "login_id", login.ID, "database_id", row.ID, "err", err)
		return err
	}
	if _, err := s.Q.SetDbLoginStatus(ctx, db.SetDbLoginStatusParams{ID: login.ID, Status: string(contracts.DbLoginReady)}); err != nil {
		return fmt.Errorf("set login ready: %w", err)
	}
	// A password changed while a window is open must not change who can connect.
	if err := s.converge(ctx, row); err != nil {
		s.log().Error("desktop access converge after login failed", "database_id", row.ID, "err", err)
		return err
	}
	return s.audit(ctx, job.RequestedBy, row, auditLoginSet, map[string]any{
		"login_id": login.ID.String(), "access": login.Access, "role_name": login.RoleName,
	})
}

// verifierError marks a verifier that failed validation (permanent).
type verifierError struct{ err error }

func (e *verifierError) Error() string { return e.err.Error() }
func (e *verifierError) Unwrap() error { return e.err }

// loginScript opens the sealed verifier, validates it and builds the script
// that writes the role or user (disabled, unless the login has an open window
// right now). It touches nothing.
func (s *Service) loginScript(ctx context.Context, row db.Database, login db.DbLogin) (string, error) {
	if s.Sealer == nil {
		return "", errors.New("no sealer to open the login verifier")
	}
	if login.SealedVerifier == nil {
		return "", &verifierError{err: ErrBadVerifier}
	}
	v, err := s.Sealer.OpenSealed(login.SealedVerifier, login.KeyID.String)
	if err != nil {
		return "", &verifierError{err: errors.New("the sealed verifier could not be opened")}
	}
	write := login.Access == string(contracts.DbAccessWrite)
	var script string
	switch contracts.DatabaseKind(row.Kind) {
	case contracts.DatabasePostgres:
		if script, err = PostgresLoginScript(login.RoleName, v.Value(), write); err != nil {
			return "", &verifierError{err: err}
		}
	case contracts.DatabaseRedis:
		on, oerr := s.hasOpenGrant(ctx, row.ID, login.ID)
		if oerr != nil {
			return "", oerr
		}
		if script, err = redisSetUser(login.RoleName, v.Value(), write, on); err != nil {
			return "", &verifierError{err: err}
		}
	default:
		return "", queue.Permanent(fmt.Errorf("unknown database kind %q", row.Kind))
	}
	return script, nil
}

// applyLogin writes the role or user.
func (s *Service) applyLogin(ctx context.Context, row db.Database, login db.DbLogin) error {
	script, err := s.loginScript(ctx, row, login)
	if err != nil {
		return err
	}
	if err := s.requireRunning(ctx, row); err != nil {
		return err
	}
	if _, err := s.execRole(ctx, row, script); err != nil {
		return fmt.Errorf("write login: %w", err)
	}
	return nil
}

// roleState is what the database holds for one login role right now.
type roleState struct {
	exists   bool
	write    bool
	known    bool // write is only meaningful when known
	sessions int
}

func (s *Service) roleState(ctx context.Context, row db.Database, role string) (roleState, error) {
	switch contracts.DatabaseKind(row.Kind) {
	case contracts.DatabasePostgres:
		out, err := s.exec(ctx, row, postgresListScript())
		if err != nil {
			return roleState{}, fmt.Errorf("read the login role: %w", err)
		}
		roles, err := parsePostgresRoles(out)
		if err != nil {
			return roleState{}, err
		}
		for _, r := range roles {
			if r.Name == role {
				return roleState{exists: true, write: r.Writer, known: r.WriterKnown, sessions: r.Sessions}, nil
			}
		}
	case contracts.DatabaseRedis:
		out, err := s.exec(ctx, row, "ACL LIST\n")
		if err != nil {
			return roleState{}, fmt.Errorf("read the login user: %w", err)
		}
		for _, u := range parseACLList(out) {
			if u.Name == role {
				return roleState{exists: true, write: u.Write, known: true}, nil
			}
		}
	}
	return roleState{}, nil
}

// setUpLogin writes the login's role. A change of level ends the old access
// first: the open window is closed, the gateway cut and every session of the
// login ended BEFORE the grants change, so a session opened at the old level
// cannot outlive it. A regenerated password at the same level ends the sessions
// of the old password and keeps the window.
func (s *Service) setUpLogin(ctx context.Context, row db.Database, login db.DbLogin, actor uuid.NullUUID) error {
	// A verifier that is not valid ends here, before anything touches the database.
	if _, err := s.loginScript(ctx, row, login); err != nil {
		return err
	}
	if err := s.requireRunning(ctx, row); err != nil {
		return err
	}
	if contracts.DatabaseKind(row.Kind) == contracts.DatabasePostgres {
		// Idempotent, and it reaches databases that existed before it did.
		if _, err := s.exec(ctx, row, dbmgr.PostgresHardenScript()); err != nil {
			return fmt.Errorf("harden the database: %w", err)
		}
	}
	st, err := s.roleState(ctx, row, login.RoleName)
	if err != nil {
		return err
	}
	changed := st.exists && st.known && st.write != (login.Access == string(contracts.DbAccessWrite))
	if changed {
		if err := s.endForLevelChange(ctx, row, login, actor); err != nil {
			return err
		}
	}
	if err := s.applyLogin(ctx, row, login); err != nil {
		return err
	}
	if st.exists && !changed {
		if err := s.endSessions(ctx, row, login.RoleName); err != nil {
			return fmt.Errorf("end the sessions of the old password: %w", err)
		}
	}
	return nil
}

// endForLevelChange closes the login's open window, cuts the gateway for it and
// ends all its sessions, leaving the role disabled.
func (s *Service) endForLevelChange(ctx context.Context, row db.Database, login db.DbLogin, actor uuid.NullUUID) error {
	ids, err := s.Q.CloseLiveWindowsForLogin(ctx, db.CloseLiveWindowsForLoginParams{LoginID: login.ID, Reason: string(contracts.DbClosedReplaced)})
	if err != nil {
		return fmt.Errorf("close windows: %w", err)
	}
	for _, wid := range ids {
		if err := s.auditWindowOnce(ctx, actor, row, auditWindowClose, wid, map[string]any{
			"login_id": login.ID.String(), "access": login.Access, "role_name": login.RoleName, "reason": string(contracts.DbClosedReplaced),
		}); err != nil {
			return err
		}
	}
	// Gateway first (converge cuts it before it touches the database); its other
	// results do not matter here, the end of set-up converges again.
	if err := s.converge(ctx, row); err != nil {
		s.log().Warn("converge before a level change", "database_id", row.ID, "err", err)
	}
	return s.endAccess(ctx, row, login.RoleName)
}

// endAccess ends all access of one login role: Postgres terminates, disables and
// terminates again; Redis turns the user off and kills its clients.
func (s *Service) endAccess(ctx context.Context, row db.Database, role string) error {
	if !ValidRole(role) {
		return errors.New("bad role name")
	}
	if err := s.requireRunning(ctx, row); err != nil {
		return err
	}
	switch contracts.DatabaseKind(row.Kind) {
	case contracts.DatabasePostgres:
		return s.endAccessPostgres(ctx, row, role)
	case contracts.DatabaseRedis:
		st, err := s.roleState(ctx, row, role)
		if err != nil || !st.exists {
			return err
		}
		if _, err := s.exec(ctx, row, "ACL SETUSER "+role+" off\n"); err != nil {
			return fmt.Errorf("disable redis user: %w", err)
		}
		return s.killRedisClients(ctx, row, role)
	}
	return fmt.Errorf("unknown database kind %q", row.Kind)
}

func (s *Service) hasOpenGrant(ctx context.Context, databaseID, loginID uuid.UUID) (bool, error) {
	gs, err := s.Q.ListOpenGrantsForDatabase(ctx, databaseID)
	if err != nil {
		return false, fmt.Errorf("list open windows: %w", err)
	}
	for _, g := range gs {
		if g.LoginID == loginID {
			return true, nil
		}
	}
	return false, nil
}

func (s *Service) requireRunning(ctx context.Context, row db.Database) error {
	st, err := s.Docker.InspectState(ctx, row.ContainerName.String)
	if err != nil {
		return fmt.Errorf("inspect database container: %w", err)
	}
	if !st.Exists || !st.Running {
		return errDBNotRunning
	}
	return nil
}

// ---------------------------------------------------------------- windows

// HandleOpen is db_access_open. It is safe to run at any time and in any order
// relative to a close: it reads the window fresh under the lock, never opens a
// closed or expired one, and never extends the expiry (the time is the row's).
func (s *Service) HandleOpen(ctx context.Context, job db.Job) error {
	id, err := windowID(job, "db_access_open")
	if err != nil {
		return err
	}
	if err := s.configured(); err != nil {
		if s.Q != nil {
			_, _ = s.Q.CloseDbWindow(context.WithoutCancel(ctx), db.CloseDbWindowParams{ID: id, Status: string(contracts.DbWindowFailed), Error: text(msgNotConfigured)})
		}
		return queue.Permanent(err)
	}
	w, err := s.Q.GetDbWindowForAgent(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("load window: %w", err)
	}
	ctx, unlock, err := s.lockDatabase(ctx, w.DatabaseID)
	if err != nil {
		return fmt.Errorf("lock database: %w", err)
	}
	defer unlock()
	if w, err = s.Q.GetDbWindowForAgent(ctx, id); errors.Is(err, pgx.ErrNoRows) {
		return nil
	} else if err != nil {
		return fmt.Errorf("reload window: %w", err)
	}
	row, found, err := s.loadDatabase(ctx, w.DatabaseID)
	if err != nil {
		return err
	}
	if !found {
		return nil
	}
	// A close that ran first (or an expiry) wins: nothing to open.
	if w.WindowStatus != string(contracts.DbWindowRequested) && w.WindowStatus != string(contracts.DbWindowOpen) {
		return s.converge(ctx, row)
	}
	if !w.ExpiresAt.After(s.now()) {
		return s.expireWindow(ctx, row, w)
	}
	if err := s.authorizeUse(ctx, job, w.ProjectID, w.UserID, w.Access); err != nil {
		s.failWindow(ctx, row, w, job, msgForbidden)
		_ = s.converge(context.WithoutCancel(ctx), row)
		return err
	}
	if _, ok := NormEmail(w.Email); !ok {
		s.failWindow(ctx, row, w, job, msgBadEmail)
		_ = s.converge(context.WithoutCancel(ctx), row)
		return queue.Permanent(errors.New("the account email is not plain ASCII"))
	}
	if !w.EmailVerified {
		s.failWindow(ctx, row, w, job, msgUnverified)
		_ = s.converge(context.WithoutCancel(ctx), row)
		return queue.Permanent(errors.New("the account email is not verified"))
	}
	switch row.Status {
	case string(contracts.DatabaseReady):
	case string(contracts.DatabaseDeleting):
		s.failWindow(ctx, row, w, job, msgGone)
		return queue.Permanent(errors.New("the database is being deleted"))
	default:
		if isLastAttempt(job) {
			s.failWindow(ctx, row, w, job, msgOpenFailed)
		}
		return fmt.Errorf("the database is %s, not ready yet", row.Status)
	}
	switch w.LoginStatus {
	case string(contracts.DbLoginReady):
	case string(contracts.DbLoginPending):
		if isLastAttempt(job) {
			s.failWindow(ctx, row, w, job, msgOpenFailed)
		}
		return errors.New("the login is not ready yet")
	default:
		s.failWindow(ctx, row, w, job, msgOpenFailed)
		return queue.Permanent(fmt.Errorf("the login is %s", w.LoginStatus))
	}
	if w.Access == string(contracts.DbAccessWrite) && row.ReadOnlyGuard {
		s.failWindow(ctx, row, w, job, msgGuard)
		return queue.Permanent(errors.New("a write window is refused while the read-only guard is on"))
	}

	n, err := s.Q.OpenDbWindowIfLive(ctx, w.WindowID)
	if err != nil {
		return fmt.Errorf("mark window open: %w", err)
	}
	if n == 0 {
		// Not requested any more: already open (a retry), or closed meanwhile.
		cur, err := s.Q.GetDbWindowForAgent(ctx, id)
		if err != nil {
			return fmt.Errorf("reload window: %w", err)
		}
		if cur.WindowStatus != string(contracts.DbWindowOpen) || !cur.ExpiresAt.After(s.now()) {
			return s.converge(ctx, row)
		}
	}
	fresh := n > 0
	if !fresh {
		// A retry of an open that never finished (its audit row is written last)
		// must still end the sessions of the window it replaced.
		cnt, err := s.Q.CountAuditForWindow(ctx, db.CountAuditForWindowParams{Action: auditWindowOpen, WindowID: w.WindowID.String()})
		if err != nil {
			return fmt.Errorf("check audit: %w", err)
		}
		fresh = cnt == 0
	}
	if fresh {
		// A new window starts clean: the panel closed the window it replaced
		// without a job, and its sessions on this same role must end.
		if err := s.endSessions(ctx, row, w.RoleName); err != nil && !errors.Is(err, errDBNotRunning) {
			return err
		}
	}
	if err := s.converge(ctx, row); err != nil {
		if ctx.Err() == nil && (isLastAttempt(job) || queue.IsPermanent(err)) {
			s.failWindow(ctx, row, w, job, msgOpenFailed)
			_ = s.converge(context.WithoutCancel(ctx), row) // take back whatever it half did
		}
		s.log().Error("db_access_open failed", "window_id", w.WindowID, "database_id", row.ID, "err", err)
		return err
	}
	return s.auditWindowOnce(ctx, job.RequestedBy, row, auditWindowOpen, w.WindowID, map[string]any{
		"login_id": w.LoginID.String(), "access": w.Access, "role_name": w.RoleName,
		"ttl_minutes": int(w.ExpiresAt.Sub(w.CreatedAt).Round(time.Minute) / time.Minute),
	})
}

// HandleClose is db_access_close. The window row may already be closed (the
// panel did it); the job then still brings the database and the gateway in
// line with the rows. A later window of the same login is never touched.
func (s *Service) HandleClose(ctx context.Context, job db.Job) error {
	id, err := windowID(job, "db_access_close")
	if err != nil {
		return err
	}
	if err := s.configured(); err != nil {
		return queue.Permanent(err)
	}
	w, err := s.Q.GetDbWindowForAgent(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("load window: %w", err)
	}
	ctx, unlock, err := s.lockDatabase(ctx, w.DatabaseID)
	if err != nil {
		return fmt.Errorf("lock database: %w", err)
	}
	defer unlock()
	if w, err = s.Q.GetDbWindowForAgent(ctx, id); errors.Is(err, pgx.ErrNoRows) {
		return nil
	} else if err != nil {
		return fmt.Errorf("reload window: %w", err)
	}
	row, found, err := s.loadDatabase(ctx, w.DatabaseID)
	if err != nil {
		return err
	}
	if !found {
		return nil
	}
	byOwner, err := s.authorizeEnd(ctx, job, w.ProjectID, w.UserID)
	if err != nil {
		return err
	}
	reason := contracts.DbClosedUser
	if !byOwner {
		reason = contracts.DbClosedAdmin
	}
	n, err := s.Q.CloseDbWindow(ctx, db.CloseDbWindowParams{
		ID: w.WindowID, Status: string(contracts.DbWindowClosed), Reason: text(string(reason)), ClosedBy: job.RequestedBy,
	})
	if err != nil {
		return fmt.Errorf("close window: %w", err)
	}
	if err := s.converge(ctx, row); err != nil {
		s.log().Error("db_access_close failed", "window_id", w.WindowID, "database_id", row.ID, "err", err)
		return err
	}
	closedReason := string(reason)
	if n == 0 {
		closedReason = w.ClosedReason.String // closed earlier (panel, reaper): audit it as it was
	}
	if closedReason == "" {
		closedReason = string(contracts.DbClosedUser)
	}
	return s.auditWindowOnce(ctx, job.RequestedBy, row, auditWindowClose, w.WindowID, map[string]any{
		"login_id": w.LoginID.String(), "access": w.Access, "role_name": w.RoleName, "reason": closedReason,
	})
}

// expireWindow closes a window whose time is up and brings everything in line.
func (s *Service) expireWindow(ctx context.Context, row db.Database, w db.GetDbWindowForAgentRow) error {
	if _, err := s.Q.CloseDbWindow(ctx, db.CloseDbWindowParams{
		ID: w.WindowID, Status: string(contracts.DbWindowClosed), Reason: text(string(contracts.DbClosedExpired)),
	}); err != nil {
		return fmt.Errorf("close expired window: %w", err)
	}
	if err := s.converge(ctx, row); err != nil {
		return err
	}
	return s.auditWindowOnce(ctx, uuid.NullUUID{}, row, auditWindowClose, w.WindowID, map[string]any{
		"login_id": w.LoginID.String(), "access": w.Access, "role_name": w.RoleName, "reason": string(contracts.DbClosedExpired),
	})
}

func windowID(job db.Job, typ string) (uuid.UUID, error) {
	var p contracts.DbWindowPayload
	if err := json.Unmarshal(job.Payload, &p); err != nil {
		return uuid.Nil, queue.Permanent(fmt.Errorf("bad %s payload: %w", typ, err))
	}
	id, err := uuid.Parse(p.WindowID)
	if err != nil {
		return uuid.Nil, queue.Permanent(fmt.Errorf("bad window id in payload: %w", err))
	}
	return id, nil
}

// ---------------------------------------------------------------- remove

// HandleRemove is db_access_remove: close any window, drop the role, scrub the verifier.
func (s *Service) HandleRemove(ctx context.Context, job db.Job) error {
	var p contracts.DbLoginPayload
	if err := json.Unmarshal(job.Payload, &p); err != nil {
		return queue.Permanent(fmt.Errorf("bad db_access_remove payload: %w", err))
	}
	id, err := uuid.Parse(p.LoginID)
	if err != nil {
		return queue.Permanent(fmt.Errorf("bad login id in payload: %w", err))
	}
	if err := s.configured(); err != nil {
		return queue.Permanent(err)
	}
	login, err := s.Q.GetDbLogin(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("load login: %w", err)
	}
	ctx, unlock, err := s.lockDatabase(ctx, login.DatabaseID)
	if err != nil {
		return fmt.Errorf("lock database: %w", err)
	}
	defer unlock()
	if login, err = s.Q.GetDbLogin(ctx, id); errors.Is(err, pgx.ErrNoRows) {
		return nil
	} else if err != nil {
		return fmt.Errorf("reload login: %w", err)
	}
	if login.Status == string(contracts.DbLoginRevoked) {
		return nil
	}
	row, found, err := s.loadDatabase(ctx, login.DatabaseID)
	if err != nil {
		return err
	}
	if !found {
		return nil
	}
	byOwner, err := s.authorizeEnd(ctx, job, login.ProjectID, login.UserID)
	if err != nil {
		return err
	}
	reason, closed := contracts.DbRevokedUser, contracts.DbClosedUser
	if !byOwner {
		reason, closed = contracts.DbRevokedAdmin, contracts.DbClosedAdmin
	}
	// The panel answers 409 while this job is queued, so it must end: on the last
	// attempt an unreachable database no longer blocks it (the sweep drops the role).
	return s.removeLogin(ctx, row, login, reason, closed, job.RequestedBy, isLastAttempt(job))
}

// removeLogin ends a login for good, in the order that cuts access fastest:
// close its windows in the rows, cut the gateway (the grants file shrinks before
// any database statement), end every session and disable the role, and only
// then the cleanup (REASSIGN, DROP), which can wait for locks the app holds and
// is retried by the orphan sweep: a cleanup that cannot finish does not keep the
// login alive or its access open. ignoreExec is for a database that is being
// deleted: its role goes with the data, so a container that cannot be reached
// is not an error.
func (s *Service) removeLogin(ctx context.Context, row db.Database, login db.DbLogin, reason contracts.DbLoginRevokedReason,
	closed contracts.DbWindowClosedReason, actor uuid.NullUUID, ignoreExec bool) error {
	ids, err := s.Q.CloseLiveWindowsForLogin(ctx, db.CloseLiveWindowsForLoginParams{LoginID: login.ID, Reason: string(closed)})
	if err != nil {
		return fmt.Errorf("close windows: %w", err)
	}
	for _, wid := range ids {
		if err := s.auditWindowOnce(ctx, actor, row, auditWindowClose, wid, map[string]any{
			"login_id": login.ID.String(), "access": login.Access, "role_name": login.RoleName, "reason": string(closed),
		}); err != nil {
			return err
		}
	}
	// 1. The gateway first: the windows are closed in the rows, so nothing of
	// this login stays in the grants file (and the gateway goes when it was the last).
	grants, gerr := s.Q.ListOpenGrantsForDatabase(ctx, row.ID)
	if gerr == nil {
		gerr = s.cutGateway(ctx, row, grants)
	}
	if gerr != nil && !ignoreExec {
		return fmt.Errorf("cut the gateway: %w", gerr)
	}
	// 2. End the access in the database.
	if err := s.endAccess(ctx, row, login.RoleName); err != nil {
		if !ignoreExec || ctx.Err() != nil {
			return fmt.Errorf("end the login's access: %w", err)
		}
		s.log().Warn("login access not ended, the database is going away", "database_id", row.ID, "login_id", login.ID)
	} else if err := s.dropRole(ctx, row, login.RoleName); err != nil {
		// 3. Cleanup. The access has ended; the orphan sweep retries the drop.
		if ignoreExec && ctx.Err() == nil {
			s.log().Warn("login role not dropped, the database is going away", "database_id", row.ID, "login_id", login.ID)
		} else {
			s.log().Warn("login role not dropped yet, the sweep retries", "database_id", row.ID, "login_id", login.ID, "err", err)
		}
	}
	n, err := s.Q.RevokeDbLogin(ctx, db.RevokeDbLoginParams{ID: login.ID, Reason: string(reason), RevokedBy: actor})
	if err != nil {
		return fmt.Errorf("revoke login: %w", err)
	}
	// Whatever windows were open must leave the grants file now.
	if gerr := s.converge(ctx, row); gerr != nil {
		if !ignoreExec {
			return gerr
		}
		s.log().Warn("gateway not updated after removing a login", "database_id", row.ID)
	}
	if n > 0 {
		return s.audit(ctx, actor, row, auditLoginRemoved, map[string]any{
			"login_id": login.ID.String(), "access": login.Access, "role_name": login.RoleName, "reason": string(reason),
		})
	}
	return nil
}

// dropRole removes the role or user: the cleanup that follows endAccess. A
// database container that is not running returns errDBNotRunning.
func (s *Service) dropRole(ctx context.Context, row db.Database, role string) error {
	if !ValidRole(role) {
		return errors.New("bad role name")
	}
	if err := s.requireRunning(ctx, row); err != nil {
		return err
	}
	switch contracts.DatabaseKind(row.Kind) {
	case contracts.DatabasePostgres:
		script, err := postgresDropScript(role)
		if err != nil {
			return err
		}
		_, err = s.execRole(ctx, row, script)
		return err
	case contracts.DatabaseRedis:
		_, err := s.exec(ctx, row, "ACL DELUSER "+role+"\n") // closes its live connections
		return err
	}
	return fmt.Errorf("unknown database kind %q", row.Kind)
}

// RevokeAllForDatabase removes every login and window of a database, then the
// gateway, its route and its files. database_delete calls it first (through
// dbmgr.AccessRevoker). It does not depend on the desktop configuration: it
// removes what exists, so a database can always be deleted. It takes the access
// lock, never the "database:" lock the delete job holds.
func RevokeAllForDatabase(ctx context.Context, d deps.Deps, databaseID string) error {
	return New(d).RevokeAll(ctx, databaseID)
}

// RevokeAll is the method behind RevokeAllForDatabase.
func (s *Service) RevokeAll(ctx context.Context, databaseID string) error {
	id, err := uuid.Parse(databaseID)
	if err != nil {
		return fmt.Errorf("bad database id: %w", err)
	}
	if s.Q == nil {
		return nil
	}
	ctx, unlock, err := s.lockDatabase(ctx, id)
	if err != nil {
		return fmt.Errorf("lock database: %w", err)
	}
	defer unlock()
	row, found, err := s.loadDatabase(ctx, id)
	if err != nil {
		return err
	}
	if !found {
		return nil
	}
	logins, err := s.Q.ListDbLoginsForDatabase(ctx, id)
	if err != nil {
		return fmt.Errorf("list logins: %w", err)
	}
	for _, l := range logins {
		if err := s.removeLogin(ctx, row, l, contracts.DbRevokedDbDeleted, contracts.DbClosedDbDeleted, uuid.NullUUID{}, true); err != nil {
			return err
		}
	}
	if _, err := s.Q.CloseLiveWindowsForDatabase(ctx, db.CloseLiveWindowsForDatabaseParams{DatabaseID: id, Reason: string(contracts.DbClosedDbDeleted)}); err != nil {
		return fmt.Errorf("close windows: %w", err)
	}
	// Gateway, route and files go whatever the rows say, so the project network
	// is not held up by a leftover.
	return s.removeGateway(ctx, row)
}

// ---------------------------------------------------------------- helpers

func shortID(id uuid.UUID) string { return strings.ReplaceAll(id.String(), "-", "")[20:] }
