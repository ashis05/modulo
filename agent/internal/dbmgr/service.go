package dbmgr

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/ashis05/modulo/agent/internal/authz"
	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/agent/internal/deploy"
	"github.com/ashis05/modulo/agent/internal/deps"
	"github.com/ashis05/modulo/agent/internal/dockerx"
	"github.com/ashis05/modulo/agent/internal/keylock"
	"github.com/ashis05/modulo/agent/internal/queue"
	"github.com/ashis05/modulo/agent/internal/secrets"
	"github.com/ashis05/modulo/contracts"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Sealer is what the lifecycle needs from *secrets.Service.
type Sealer interface {
	SealOwn(plain []byte) (sealed []byte, keyID string, err error)
	OpenSealed(sealed []byte, keyID string) (secrets.Secret, error)
}

// Store is the part of db.Queries the lifecycle uses.
type Store interface {
	GetDatabase(ctx context.Context, id uuid.UUID) (db.Database, error)
	CompareAndSetDatabaseSecrets(ctx context.Context, arg db.CompareAndSetDatabaseSecretsParams) (db.Database, error)
	TransitionDatabaseStatus(ctx context.Context, arg db.TransitionDatabaseStatusParams) (int64, error)
	SetDatabaseHealth(ctx context.Context, arg db.SetDatabaseHealthParams) (int64, error)
	DeleteDatabase(ctx context.Context, id uuid.UUID) (int64, error)
	// BlockDatabaseDelete puts a 'deleting' database back to ready or error and
	// records why the delete stopped.
	BlockDatabaseDelete(ctx context.Context, arg db.BlockDatabaseDeleteParams) (int64, error)
	InsertAudit(ctx context.Context, arg db.InsertAuditParams) error
	IsPlatformAdmin(ctx context.Context, id uuid.UUID) (bool, error)
	GetUserAccessKinds(ctx context.Context, id uuid.UUID) ([]string, error)
	GetMembershipRole(ctx context.Context, arg db.GetMembershipRoleParams) (db.GetMembershipRoleRow, error)
	// deploy.NetworkStore, for freeing the project network after a delete.
	CountInflightDeploymentsForProject(ctx context.Context, arg db.CountInflightDeploymentsForProjectParams) (int64, error)
	ClearProjectSubnet(ctx context.Context, id uuid.UUID) error
	// Rotation.
	SetDatabasePasswordPending(ctx context.Context, arg db.SetDatabasePasswordPendingParams) (db.Database, error)
	ClearDatabaseRotationMarker(ctx context.Context, arg db.ClearDatabaseRotationMarkerParams) (int64, error)
	// SwitchDatabaseNames is the last step of database_rename.
	SwitchDatabaseNames(ctx context.Context, arg db.SwitchDatabaseNamesParams) (int64, error)
}

var _ Store = (*db.Queries)(nil)

// Locker serialises work per database across jobs (and across agents).
type Locker interface {
	Lock(ctx context.Context, key string) (unlock func(), err error)
}

// AccessRevoker ends every desktop login of a database. It is a
// field, set at registration, because dbaccess imports this package. Nil is a
// no-op.
type AccessRevoker interface {
	RevokeAllForDatabase(ctx context.Context, databaseID string) error
}

// Redeployer queues a redeploy of an app's live deployment (rotation).
type Redeployer interface {
	// RedeployTargets lists the database's linked apps that have a live
	// deployment and no queued one.
	RedeployTargets(ctx context.Context, databaseID uuid.UUID) ([]RedeployTarget, error)
	// QueueRedeploy inserts the deployment and its deploy job in one transaction.
	QueueRedeploy(ctx context.Context, t RedeployTarget, requester uuid.UUID) error
}

// FinalBackup is what database_delete needs from the backup service. dbmgr
// cannot import backup (backup imports dbmgr), so it is a field set at wiring.
// Nil means no final backups: a delete behaves as it did without backups.
type FinalBackup interface {
	// FinalApplies: the project has an enabled, tested target (and, for Redis,
	// include_redis), so this delete needs a final backup unless skipped.
	FinalApplies(ctx context.Context, d db.Database) (bool, error)
	// TakeFinal makes the backup and waits for it. It returns the backups row id
	// and "" on success, a fixed code when the backup failed, or an error when
	// nothing was decided and the job should retry.
	TakeFinal(ctx context.Context, job db.Job, d db.Database) (backupID uuid.UUID, code string, err error)
}

// Service runs database_create, database_restart, database_delete and
// database_rotate_password.
type Service struct {
	Store      Store
	Docker     dockerx.Docker
	Sealer     Sealer
	Locker     Locker
	Redeployer Redeployer
	Revoker    AccessRevoker
	Final      FinalBackup
	// Snapshots removes a database's pre-release snapshot files before its row
	// goes (nil in tests that do not need it). A failure is logged and
	// never blocks the delete: the snapshot sweeper removes what is left.
	Snapshots SnapshotCleaner
	// AssignSubnet gives the project its /24 (deploy.AssignSubnet in production).
	AssignSubnet func(ctx context.Context, projectID uuid.UUID) (int, error)
	// Traefik is the container joined to every project network.
	Traefik string
	// HealthTimeout bounds the wait for a healthy container (default 120 s).
	HealthTimeout time.Duration
	// PollEvery is the health poll interval (default 2 s).
	PollEvery time.Duration
	Log       *slog.Logger
	// HammerLocks makes a role change run beside a second session that keeps
	// ending whoever holds the role row (WithLockHolderHammer). On in production.
	HammerLocks bool
	// NamePrefix and RolePrefix override the configured families for
	// database_rename (tests); empty uses runtimenames (DATABASE_NAME_PREFIX and
	// DATABASE_ROLE_PREFIX).
	NamePrefix, RolePrefix string
}

// SnapshotCleaner deletes snapshot files (implemented by snapshot.Manager).
type SnapshotCleaner interface {
	DeleteForDatabase(ctx context.Context, databaseID uuid.UUID) error
}

// NewService builds the production service. The caller sets Revoker (it lives
// in dbaccess, which imports this package).
func NewService(d deps.Deps) *Service {
	s := &Service{
		Store: d.Q, Docker: d.Docker, Traefik: d.Config.TraefikContainer, Log: d.Log,
		Locker:      poolLocker{pool: d.Pool},
		Redeployer:  &poolRedeployer{pool: d.Pool},
		HammerLocks: true,
		AssignSubnet: func(ctx context.Context, projectID uuid.UUID) (int, error) {
			return deploy.AssignSubnet(ctx, d.Pool, projectID)
		},
	}
	if d.Secrets != nil {
		s.Sealer = d.Secrets
	}
	return s
}

func (s *Service) log() *slog.Logger {
	if s.Log != nil {
		return s.Log
	}
	return slog.Default()
}

func (s *Service) healthTimeout() time.Duration {
	if s.HealthTimeout > 0 {
		return s.HealthTimeout
	}
	return 120 * time.Second
}

func (s *Service) pollEvery() time.Duration {
	if s.PollEvery > 0 {
		return s.PollEvery
	}
	return 2 * time.Second
}

// poolLocker is the per-key lock of keylock (the same one dbaccess uses): a
// Postgres advisory lock behind an in-process queue, keyed "database:<id>", so
// a waiting job holds no pool connection.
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

// load parses the payload, takes the per-database lock and only then reads the
// row, so a job never acts on a row another job is changing. A missing row
// returns (zero, nil, nil): nothing to do.
func (s *Service) load(ctx context.Context, job db.Job, typ string) (lctx context.Context, row db.Database, unlock func(), err error) {
	if s.Docker == nil {
		return ctx, row, nil, queue.Permanent(errors.New("the agent has no Docker client configured"))
	}
	var p contracts.DatabasePayload
	if err := json.Unmarshal(job.Payload, &p); err != nil {
		return ctx, row, nil, queue.Permanent(fmt.Errorf("bad %s payload: %w", typ, err))
	}
	id, err := uuid.Parse(p.DatabaseID)
	if err != nil {
		return ctx, row, nil, queue.Permanent(fmt.Errorf("bad database id in payload: %w", err))
	}
	// lctx ends if the lock is lost with its connection: the work goes on under it.
	lctx, unlock, err = keylock.Via(ctx, s.Locker, "database:"+id.String())
	if err != nil {
		return ctx, row, nil, fmt.Errorf("lock database: %w", err)
	}
	row, err = s.Store.GetDatabase(lctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		s.log().Info(typ+": the database is already gone", "database_id", id)
		unlock()
		return ctx, row, nil, nil
	}
	if err != nil {
		unlock()
		return ctx, row, nil, fmt.Errorf("load database: %w", err)
	}
	if job.ProjectID.Valid && job.ProjectID.UUID != row.ProjectID {
		unlock()
		return ctx, row, nil, queue.Permanent(fmt.Errorf("%s job and database are in different projects", typ))
	}
	return lctx, row, unlock, nil
}

// authorize is the role re-check. The queue checks it too, but only
// when the job has a requester.
func (s *Service) authorize(ctx context.Context, job db.Job, row db.Database, action string) error {
	if !job.RequestedBy.Valid {
		return queue.Permanent(fmt.Errorf("%s needs a requester", action))
	}
	access, err := authz.CheckSignIn(ctx, s.Store, job.RequestedBy.UUID)
	if err != nil {
		return err
	}
	if access != authz.AccessAllowed {
		return queue.Permanent(errors.New("forbidden: the requester is blocked or no longer on the allowlist"))
	}
	admin, err := s.Store.IsPlatformAdmin(ctx, job.RequestedBy.UUID)
	if errors.Is(err, pgx.ErrNoRows) {
		return queue.Permanent(errors.New("the requester no longer exists"))
	}
	if err != nil {
		return fmt.Errorf("check platform admin: %w", err)
	}
	role := ""
	m, err := s.Store.GetMembershipRole(ctx, db.GetMembershipRoleParams{ProjectID: row.ProjectID, UserID: job.RequestedBy.UUID})
	switch {
	case errors.Is(err, pgx.ErrNoRows):
	case err != nil:
		return fmt.Errorf("check membership: %w", err)
	default:
		role = m.Role
	}
	if !authz.Allowed(role, admin, action) {
		return queue.Permanent(fmt.Errorf("forbidden: the requester may not do %s here", action))
	}
	return nil
}

// transition moves the status only from one of the expected ones. changed is
// false when somebody else (the panel marking it deleting) got there first; the
// caller then stops and never overwrites it.
func (s *Service) transition(ctx context.Context, id uuid.UUID, from []string, to contracts.DatabaseStatus, msg string) (changed bool, err error) {
	n, err := s.Store.TransitionDatabaseStatus(ctx, db.TransitionDatabaseStatusParams{
		ID: id, FromStatuses: from, ToStatus: string(to),
		Error: pgtype.Text{String: msg, Valid: msg != ""},
	})
	if err != nil {
		return false, fmt.Errorf("set status %s: %w", to, err)
	}
	return n > 0, nil
}

func str(s ...contracts.DatabaseStatus) []string {
	out := make([]string, len(s))
	for i, v := range s {
		out[i] = string(v)
	}
	return out
}

// stepError names the step that failed. Its text is what the user sees in
// databases.error, so it never wraps the underlying error text.
type stepError struct {
	step string
	err  error
}

func (e *stepError) Error() string { return e.step + ": " + e.err.Error() }
func (e *stepError) Unwrap() error { return e.err }

func step(name string, err error) error {
	if err == nil {
		return nil
	}
	return &stepError{step: name, err: err}
}

// unhealthyError is a handled result: the container never became healthy.
type unhealthyError struct{ msg string }

func (e *unhealthyError) Error() string { return e.msg }

// failMessage is the fixed text stored in databases.error. No error text from
// Docker or Postgres goes in: it could echo a password or a path.
func failMessage(verb string, err error) string {
	var se *stepError
	if errors.As(err, &se) {
		return fmt.Sprintf("%s failed at: %s. Retry, or delete the database.", verb, se.step)
	}
	return verb + " failed. Retry, or delete the database."
}

// Handlers returns the queue handler for one of the four lifecycle job types.
func (s *Service) Handlers(t contracts.JobType) queue.Handler {
	switch t {
	case contracts.JobDatabaseCreate:
		return s.HandleCreate
	case contracts.JobDatabaseRestart:
		return s.HandleRestart
	case contracts.JobDatabaseDelete:
		return s.HandleDelete
	case contracts.JobDatabaseRotate:
		return s.HandleRotate
	case contracts.JobDatabaseRename:
		return s.HandleRename
	}
	return func(context.Context, db.Job) error {
		return queue.Permanent(fmt.Errorf("dbmgr does not handle %s", t))
	}
}

// ---------------------------------------------------------------- create

// HandleCreate is the database_create job. Every step is safe to repeat, and a
// failed create never removes the volume.
func (s *Service) HandleCreate(ctx context.Context, job db.Job) error {
	ctx, row, unlock, err := s.load(ctx, job, "database_create")
	if err != nil || unlock == nil {
		return err
	}
	defer unlock()
	switch row.Status {
	case string(contracts.DatabaseCreating), string(contracts.DatabaseError):
	case string(contracts.DatabaseReady):
		return nil
	default:
		s.log().Info("database_create: nothing to do", "database_id", row.ID, "status", row.Status)
		return nil
	}
	if job.RequestedBy.Valid {
		if err := s.authorize(ctx, job, row, "database.add"); err != nil {
			return err
		}
	} else if row.CreatedVia != string(contracts.DatabaseViaModuloYml) || !row.SourceAppID.Valid {
		// A system job may only finish what an modulo.yml build created.
		return queue.Permanent(errors.New("database_create has no requester and the database was not created by modulo.yml"))
	}

	if err := s.create(ctx, row, job); err != nil {
		var uh *unhealthyError
		if errors.As(err, &uh) {
			_, _ = s.transition(context.WithoutCancel(ctx), row.ID, str(contracts.DatabaseCreating, contracts.DatabaseError), contracts.DatabaseError, uh.msg)
			_ = s.setHealth(context.WithoutCancel(ctx), row.ID, contracts.DatabaseUnhealthy)
			return nil // handled: the UI offers Retry or Delete
		}
		if ctx.Err() == nil {
			_, _ = s.transition(context.WithoutCancel(ctx), row.ID, str(contracts.DatabaseCreating, contracts.DatabaseError), contracts.DatabaseError, failMessage("Create", err))
		}
		s.log().Error("database_create failed", "database_id", row.ID, "err", err)
		return err
	}
	return nil
}

func (s *Service) create(ctx context.Context, row db.Database, job db.Job) error {
	img, err := ImageFor(row.Kind, row.Version)
	if err != nil {
		return queue.Permanent(step("image", err))
	}
	if dockerx.IsRootUser(img.User) { // a root image is refused
		return queue.Permanent(step("image", errors.New("the image table entry runs as root")))
	}
	// 4. The passwords are stored before any container exists.
	row, err = s.ensureSecrets(ctx, row, img)
	if err != nil {
		return step("passwords", err)
	}
	pw, err := openPasswords(s.Sealer, row)
	if err != nil {
		return step("passwords", err)
	}
	// 5 to 7.
	if err := s.provision(ctx, row, img, pw); err != nil {
		return err
	}
	// 8. Init, then ready.
	if err := s.initDatabase(ctx, row, pw); err != nil {
		return step("init", err)
	}
	changed, err := s.transition(ctx, row.ID, str(contracts.DatabaseCreating, contracts.DatabaseError), contracts.DatabaseReady, "")
	if err != nil {
		return step("status", err)
	}
	if !changed {
		s.log().Info("database_create: the status changed while creating, leaving it", "database_id", row.ID)
		return nil
	}
	if err := s.setHealth(ctx, row.ID, contracts.DatabaseHealthy); err != nil {
		return step("health", err)
	}
	return step("audit", s.audit(ctx, job, row, "database.created"))
}

func (s *Service) setHealth(ctx context.Context, id uuid.UUID, h contracts.DatabaseHealth) error {
	_, err := s.Store.SetDatabaseHealth(ctx, db.SetDatabaseHealthParams{ID: id, Health: string(h)})
	return err
}

func (s *Service) audit(ctx context.Context, job db.Job, row db.Database, action string) error {
	meta := map[string]string{"slug": row.Slug, "kind": row.Kind, "version": row.Version, "project_id": row.ProjectID.String()}
	if !job.RequestedBy.Valid {
		meta["via"] = string(contracts.DatabaseViaModuloYml)
		if row.SourceAppID.Valid {
			meta["app"] = row.SourceAppID.UUID.String()
		}
	}
	b, _ := json.Marshal(meta)
	return s.Store.InsertAudit(ctx, db.InsertAuditParams{
		ActorID: job.RequestedBy, ProjectID: uuid.NullUUID{UUID: row.ProjectID, Valid: true},
		Action: action, Target: pgtype.Text{String: row.Slug, Valid: true}, Metadata: b,
	})
}

// ensureSecrets generates and seals the passwords on the first attempt. One
// compare-and-set stores them with the image, so a retry (or a second agent)
// reuses what is there; zero rows means another attempt won and the row is
// reloaded.
func (s *Service) ensureSecrets(ctx context.Context, row db.Database, img Image) (db.Database, error) {
	if row.SealedPassword != nil {
		return row, nil
	}
	n := 3
	if img.Kind == contracts.DatabaseRedis {
		n = 4
	}
	sealed := make([][]byte, 4)
	var keyID string
	for i := 0; i < n; i++ {
		pw, err := NewPassword()
		if err != nil {
			return row, err
		}
		b, k, err := s.Sealer.SealOwn([]byte(pw.Value()))
		if err != nil {
			return row, fmt.Errorf("seal password: %w", err)
		}
		sealed[i], keyID = b, k
	}
	got, err := s.Store.CompareAndSetDatabaseSecrets(ctx, db.CompareAndSetDatabaseSecretsParams{
		ID: row.ID, SealedPassword: sealed[0], SealedRoPassword: sealed[1], SealedRwPassword: sealed[2],
		SealedAdminPassword: sealed[3], KeyID: pgtype.Text{String: keyID, Valid: true},
		ImageRef: pgtype.Text{String: img.Ref, Valid: true},
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return s.Store.GetDatabase(ctx, row.ID)
	}
	if err != nil {
		return row, fmt.Errorf("store sealed passwords: %w", err)
	}
	return got, nil
}

// SpecForRow opens the row's passwords and builds and checks its container
// spec. Reconcile (J) uses it to recreate a missing container.
func (s *Service) SpecForRow(row db.Database) (dockerx.ContainerSpec, Image, dbPasswords, error) {
	img, err := ImageFor(row.Kind, row.Version)
	if err != nil {
		return dockerx.ContainerSpec{}, img, dbPasswords{}, err
	}
	pw, err := openPasswords(s.Sealer, row)
	if err != nil {
		return dockerx.ContainerSpec{}, img, pw, err
	}
	return s.buildChecked(row, img, pw)
}

func (s *Service) buildChecked(row db.Database, img Image, pw dbPasswords) (dockerx.ContainerSpec, Image, dbPasswords, error) {
	c := Creds{}
	if img.Kind == contracts.DatabaseRedis {
		c = pw.redisCreds()
	} else {
		t, err := NewPassword()
		if err != nil {
			return dockerx.ContainerSpec{}, img, pw, err
		}
		c.PGThrowaway = t.Value()
	}
	spec := BuildSpec(row, img, c)
	if p := CheckSpec(spec, img); len(p) > 0 {
		return spec, img, pw, fmt.Errorf("internal error: the database spec is not hardened: %v", p)
	}
	return spec, img, pw, nil
}

// provision is steps 5 to 7: network, volume, image, container, healthy. It
// never removes a volume.
func (s *Service) provision(ctx context.Context, row db.Database, img Image, pw dbPasswords) error {
	spec, _, _, err := s.buildChecked(row, img, pw)
	if err != nil {
		return queue.Permanent(step("spec", err))
	}
	return s.provisionContainer(ctx, row, img, pw, spec)
}

func (s *Service) provisionContainer(ctx context.Context, row db.Database, img Image, pw dbPasswords, spec dockerx.ContainerSpec) error {
	idx, err := s.AssignSubnet(ctx, row.ProjectID)
	if err != nil {
		return step("network", err)
	}
	if _, _, err := deploy.EnsureProjectNetwork(ctx, s.Docker, s.Traefik, row.ProjectID, idx); err != nil {
		return step("network", err)
	}
	if err := s.Docker.EnsureVolume(ctx, row.VolumeName.String, map[string]string{contracts.LabelDatabase: row.ID.String()}); err != nil {
		return step("volume", err)
	}
	if err := s.Docker.PullImage(ctx, spec.Image, dockerx.PullAuth{}); err != nil {
		return step("pull image", err)
	}
	if _, err := s.Docker.InspectImageUser(ctx, spec.Image); err != nil {
		return step("inspect image", err)
	}
	if err := s.ensureContainer(ctx, row, spec); err != nil {
		return err
	}
	return s.waitHealthy(ctx, row.ContainerName.String)
}

// ensureContainer: a container with this derived name is ours. One that runs
// the right image and ACL is kept (a retry does not restart a working
// database); any other is removed WITHOUT its volume and recreated.
func (s *Service) ensureContainer(ctx context.Context, row db.Database, spec dockerx.ContainerSpec) error {
	name := spec.Name
	infos, err := s.Docker.ListByLabel(ctx, map[string]string{contracts.LabelDatabase: row.ID.String()})
	if err != nil {
		return step("list containers", err)
	}
	for _, c := range infos {
		if c.Name == name && c.Running && c.Image == spec.Image {
			return nil
		}
	}
	if err := s.Docker.RemoveKeepVolumes(ctx, name); err != nil {
		return step("remove old container", err)
	}
	if _, err := s.Docker.CreateAndStart(ctx, spec); err != nil {
		return step("start container", err)
	}
	return nil
}

// waitHealthy polls the Docker health status. A container that exited, or
// never became healthy, is a handled result (the container stays for inspection).
func (s *Service) waitHealthy(ctx context.Context, name string) error {
	deadline := time.Now().Add(s.healthTimeout())
	var last dockerx.ContainerState
	for {
		st, err := s.Docker.InspectState(ctx, name)
		if err != nil {
			return step("health", err)
		}
		last = st
		if st.Exists && st.Running && st.Health == "healthy" {
			return nil
		}
		if st.Exists && !st.Running && !st.Restarting {
			return &unhealthyError{msg: fmt.Sprintf("The database container stopped (exit code %d, out of memory: %t). Retry, or delete the database.", st.ExitCode, st.OOMKilled)}
		}
		if !time.Now().Before(deadline) {
			return &unhealthyError{msg: fmt.Sprintf("The database did not become healthy in %d seconds (health: %q). Retry, or delete the database.", int(s.healthTimeout().Seconds()), last.Health)}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(s.pollEvery()):
		}
	}
}

// ---------------------------------------------------------------- restart

// HandleRestart is the database_restart job.
func (s *Service) HandleRestart(ctx context.Context, job db.Job) error {
	ctx, row, unlock, err := s.load(ctx, job, "database_restart")
	if err != nil || unlock == nil {
		return err
	}
	defer unlock()
	if err := s.authorize(ctx, job, row, "database.restart"); err != nil {
		return err
	}
	switch row.Status {
	case string(contracts.DatabaseReady), string(contracts.DatabaseError), string(contracts.DatabaseRestarting):
	default:
		return queue.Permanent(fmt.Errorf("the database is %s and cannot be restarted", row.Status))
	}
	changed, err := s.transition(ctx, row.ID, str(contracts.DatabaseReady, contracts.DatabaseError, contracts.DatabaseRestarting), contracts.DatabaseRestarting, "")
	if err != nil {
		return err
	}
	if !changed {
		return nil
	}
	if err := s.restart(ctx, row); err != nil {
		var uh *unhealthyError
		bg := context.WithoutCancel(ctx)
		if errors.As(err, &uh) {
			_, _ = s.transition(bg, row.ID, str(contracts.DatabaseRestarting), contracts.DatabaseError, uh.msg)
			_ = s.setHealth(bg, row.ID, contracts.DatabaseUnhealthy)
			return nil
		}
		if ctx.Err() == nil {
			_, _ = s.transition(bg, row.ID, str(contracts.DatabaseRestarting), contracts.DatabaseError, failMessage("Restart", err))
		}
		s.log().Error("database_restart failed", "database_id", row.ID, "err", err)
		return err
	}
	rotated := false
	if RotationPending(row) {
		// A rotation was interrupted: the row holds a password the database may
		// not accept yet. Apply it now, with the redeploys, and only then clear
		// the marker (a status change never does).
		cleared, err := s.completeRotation(ctx, row, job.RequestedBy.UUID)
		if err != nil {
			s.log().Error("database_restart: finishing the pending rotation failed", "database_id", row.ID, "err", err)
			_, _ = s.transition(context.WithoutCancel(ctx), row.ID, str(contracts.DatabaseRestarting), contracts.DatabaseReady, "")
			return err
		}
		rotated = cleared
	}
	if _, err := s.transition(ctx, row.ID, str(contracts.DatabaseRestarting), contracts.DatabaseReady, ""); err != nil {
		return err
	}
	if err := s.setHealth(ctx, row.ID, contracts.DatabaseHealthy); err != nil {
		return err
	}
	if rotated {
		if err := s.audit(ctx, job, row, "database.password_rotated"); err != nil {
			return err
		}
	}
	return s.audit(ctx, job, row, "database.restarted")
}

func (s *Service) restart(ctx context.Context, row db.Database) error {
	name := row.ContainerName.String
	st, err := s.Docker.InspectState(ctx, name)
	if err != nil {
		return step("inspect", err)
	}
	if !st.Exists {
		// Recreate from the row, but only on top of the existing data: a missing
		// volume means the data is gone, and an empty database must never pass
		// for it.
		ok, err := s.Docker.VolumeExists(ctx, row.VolumeName.String)
		if err != nil {
			return step("volume", err)
		}
		if !ok {
			return queue.Permanent(step("volume is missing", errors.New("the data volume does not exist")))
		}
		if !row.ImageRef.Valid || row.SealedPassword == nil {
			return queue.Permanent(step("row", errors.New("the database was never fully created")))
		}
		img, err := ImageFor(row.Kind, row.Version)
		if err != nil {
			return queue.Permanent(step("image", err))
		}
		pw, err := openPasswords(s.Sealer, row)
		if err != nil {
			return step("passwords", err)
		}
		return s.provision(ctx, row, img, pw)
	}
	if err := s.Docker.Stop(ctx, name, 30*time.Second); err != nil {
		return step("stop", err)
	}
	if err := s.Docker.StartContainer(ctx, name); err != nil {
		return step("start", err)
	}
	if err := s.waitHealthy(ctx, name); err != nil {
		return err
	}
	if row.Kind == string(contracts.DatabaseRedis) {
		// The ACL file is rendered from the container's env on every start; make
		// sure the app user has the row's password even if the env is older.
		return step("app password", s.applyRedisAppPassword(ctx, row))
	}
	return nil
}
