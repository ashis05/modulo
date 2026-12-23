package dbmgr

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/agent/internal/deps"
	"github.com/ashis05/modulo/agent/internal/queue"
	"github.com/ashis05/modulo/contracts"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
)

// RotationMarker is databases.error while a rotation is sealed in the row but
// not applied to the database. The panel shows it as the database's error;
// reconcile (J) sees it and calls ApplyAppPassword. While it is set the
// database still accepts the OLD password, so running apps keep working, but
// the row already holds the new one: a deploy that reads the row now would
// inject a password the database does not accept yet. Overlay (C) must wait
// for the marker to clear.
const RotationMarker = "Password rotation is pending: the new password is saved but not yet applied. It is being retried."

// RotationPending reports whether the row has a sealed-but-unapplied password.
func RotationPending(row db.Database) bool {
	return row.Error.Valid && row.Error.String == RotationMarker
}

// ApplyAppPassword makes the database accept the row's app password and no
// other. It is idempotent: every call converges, so reconcile can repair a half
// finished rotation by calling it. Postgres: ALTER ROLE app PASSWORD through
// AdminExec (the password travels on stdin, open connections survive). Redis:
// ACL SETUSER at runtime (connections survive), then, only if the container
// was created with an older ACL, recreate it from the row so a restart does not
// bring the old password back (a short outage, Redis only).
func ApplyAppPassword(ctx context.Context, d deps.Deps, row db.Database) error {
	return NewService(d).ApplyAppPassword(ctx, row)
}

// ApplyAppPassword is the method form of the function above.
func (s *Service) ApplyAppPassword(ctx context.Context, row db.Database) error {
	switch contracts.DatabaseKind(row.Kind) {
	case contracts.DatabasePostgres:
		pw, err := s.Sealer.OpenSealed(row.SealedPassword, row.KeyID.String)
		if err != nil {
			return fmt.Errorf("open app password: %w", err)
		}
		run := func(c context.Context, script string) (string, error) {
			return adminExec(c, s.Docker, s.Sealer, row, script)
		}
		script := RoleLockHoldersSQL() + fmt.Sprintf("ALTER ROLE app PASSWORD '%s';\n", pw.Value())
		if s.HammerLocks {
			_, err = WithLockHolderHammer(ctx, run, script)
		} else {
			_, err = run(ctx, script)
		}
		return err
	case contracts.DatabaseRedis:
		return s.applyRedis(ctx, row)
	}
	return fmt.Errorf("unknown database kind %q", row.Kind)
}

// applyRedisAppPassword replaces the app user's passwords with the row's, live.
func (s *Service) applyRedisAppPassword(ctx context.Context, row db.Database) error {
	pw, err := s.Sealer.OpenSealed(row.SealedPassword, row.KeyID.String)
	if err != nil {
		return fmt.Errorf("open app password: %w", err)
	}
	hash := sha256Hex(pw.Value())
	code, _, err := s.Docker.Exec(ctx, row.ContainerName.String, []string{"sh", "-c", "cat > " + AppHashFile + ".tmp && mv " + AppHashFile + ".tmp " + AppHashFile},
		strings.NewReader(hash), nil, 1024)
	if err != nil || code != 0 {
		return errors.New("write the app hash file")
	}
	if _, err := adminExec(ctx, s.Docker, s.Sealer, row, "ACL SETUSER app resetpass #"+hash+"\n"); err != nil {
		return fmt.Errorf("set app password: %w", err)
	}
	code, out, err := s.Docker.Exec(ctx, row.ContainerName.String,
		[]string{"redis-cli", "--no-auth-warning", "--user", "app", "PING"}, nil,
		[]string{"REDISCLI_AUTH=" + pw.Value()}, 1024)
	if err != nil {
		return fmt.Errorf("check app login: %w", err)
	}
	if code != 0 || !strings.Contains(out, "PONG") {
		return errors.New("the app user cannot log in with the row's password")
	}
	return nil
}

// applyRedis: make sure the container runs (recreating it from the row on the
// same volume if it is missing or stopped), then write the row's hash to the
// data volume (so restarts keep it) and set it live. Open connections survive.
func (s *Service) applyRedis(ctx context.Context, row db.Database) error {
	name := row.ContainerName.String
	st, err := s.Docker.InspectState(ctx, name)
	if err != nil {
		return fmt.Errorf("inspect: %w", err)
	}
	if !st.Exists || !st.Running {
		spec, img, pw, err := s.SpecForRow(row)
		if err != nil {
			return fmt.Errorf("build spec: %w", err)
		}
		if err := s.provisionContainer(ctx, row, img, pw, spec); err != nil {
			return err
		}
	}
	return s.applyRedisAppPassword(ctx, row)
}

// HandleRotate is the database_rotate_password job. Order: seal the new
// password into the row (with the marker, one statement), apply the row's
// password to the database, queue a redeploy of every linked app that is live,
// and only then clear the marker. A crash at any point is repaired by running
// the job (or reconcile's ApplyAppPassword) again.
func (s *Service) HandleRotate(ctx context.Context, job db.Job) error {
	ctx, row, unlock, err := s.load(ctx, job, "database_rotate_password")
	if err != nil || unlock == nil {
		return err
	}
	defer unlock()
	if err := s.authorize(ctx, job, row, "database.rotate"); err != nil {
		return err
	}
	if row.Status != string(contracts.DatabaseReady) {
		return queue.Permanent(fmt.Errorf("the database is %s: only a ready database can be rotated", row.Status))
	}

	if !RotationPending(row) {
		row, err = s.sealNewPassword(ctx, row)
		if err != nil {
			return err
		}
	}
	// Apply the row's password. If this fails the database keeps the old one and
	// the marker stays for the panel; the queue retries.
	if err := s.ApplyAppPassword(ctx, row); err != nil {
		s.log().Error("database_rotate_password: apply failed", "database_id", row.ID, "err", err)
		return fmt.Errorf("apply password: %w", err)
	}
	if err := s.redeployLinked(ctx, row, job.RequestedBy.UUID); err != nil {
		return err
	}
	if _, err := s.Store.ClearDatabaseRotationMarker(ctx, db.ClearDatabaseRotationMarkerParams{ID: row.ID, Marker: RotationMarker}); err != nil {
		return fmt.Errorf("clear rotation marker: %w", err)
	}
	return s.audit(ctx, job, row, "database.password_rotated")
}

// sealNewPassword generates the new app password and stores it with the marker.
// If another rotation won the compare-and-set, the reloaded row is used.
func (s *Service) sealNewPassword(ctx context.Context, row db.Database) (db.Database, error) {
	pw, err := NewPassword()
	if err != nil {
		return row, err
	}
	sealed, keyID, err := s.Sealer.SealOwn([]byte(pw.Value()))
	if err != nil {
		return row, fmt.Errorf("seal password: %w", err)
	}
	if keyID != row.KeyID.String {
		// The other sealed columns use the row's key id; a different one would
		// make them unreadable. Only possible after an agent key rotation.
		return row, queue.Permanent(errors.New("the agent key changed since this database was created; rotation is refused"))
	}
	got, err := s.Store.SetDatabasePasswordPending(ctx, db.SetDatabasePasswordPendingParams{
		ID: row.ID, NewSealedPassword: sealed, OldSealedPassword: row.SealedPassword, Marker: RotationMarker,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return s.Store.GetDatabase(ctx, row.ID)
	}
	if err != nil {
		return row, fmt.Errorf("store the new password: %w", err)
	}
	return got, nil
}

// completeRotation finishes a rotation the row records as pending: apply the
// row's password, queue the linked apps' redeploys, clear the marker. It is
// what restart and reconcile run when they find RotationPending. requester is
// uuid.Nil when there is none (reconcile). cleared is false if the marker had
// already gone.
func (s *Service) completeRotation(ctx context.Context, row db.Database, requester uuid.UUID) (cleared bool, err error) {
	if err := s.ApplyAppPassword(ctx, row); err != nil {
		return false, fmt.Errorf("apply the pending password: %w", err)
	}
	if err := s.redeployLinked(ctx, row, requester); err != nil {
		return false, err
	}
	n, err := s.Store.ClearDatabaseRotationMarker(ctx, db.ClearDatabaseRotationMarkerParams{ID: row.ID, Marker: RotationMarker})
	if err != nil {
		return false, fmt.Errorf("clear rotation marker: %w", err)
	}
	return n > 0, nil
}

func (s *Service) redeployLinked(ctx context.Context, row db.Database, requester uuid.UUID) error {
	if s.Redeployer == nil {
		return nil
	}
	targets, err := s.Redeployer.RedeployTargets(ctx, row.ID)
	if err != nil {
		return fmt.Errorf("list linked apps: %w", err)
	}
	for _, t := range targets {
		if err := s.Redeployer.QueueRedeploy(ctx, t, requester); err != nil {
			return fmt.Errorf("queue redeploy: %w", err)
		}
	}
	return nil
}

// RedeployTarget is a linked app with a live deployment to repeat.
type RedeployTarget struct {
	AppID, ProjectID, BuildID uuid.UUID
	ImageRef                  string
	CommitSha, CommitMessage  pgtype.Text
}

// poolRedeployer queues redeploys with the same two inserts the build uses.
type poolRedeployer struct{ pool *pgxpool.Pool }

func (r *poolRedeployer) RedeployTargets(ctx context.Context, id uuid.UUID) ([]RedeployTarget, error) {
	rows, err := db.New(r.pool).ListRotationRedeployTargets(ctx, id)
	if err != nil {
		return nil, err
	}
	out := make([]RedeployTarget, len(rows))
	for i, x := range rows {
		out[i] = RedeployTarget{AppID: x.AppID, ProjectID: x.ProjectID, BuildID: x.BuildID, ImageRef: x.ImageRef, CommitSha: x.CommitSha, CommitMessage: x.CommitMessage}
	}
	return out, nil
}

func (r *poolRedeployer) QueueRedeploy(ctx context.Context, t RedeployTarget, requester uuid.UUID) error {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	q := db.New(tx)
	by := uuid.NullUUID{UUID: requester, Valid: requester != uuid.Nil} // reconcile has no requester
	depID, err := q.InsertDeployment(ctx, db.InsertDeploymentParams{
		AppID: t.AppID, BuildID: t.BuildID, Trigger: string(contracts.DeployTriggerRedeploy), ImageRef: t.ImageRef,
		CommitSha: t.CommitSha, CommitMessage: t.CommitMessage.String, RequestedBy: by,
	})
	if err != nil {
		return fmt.Errorf("insert deployment: %w", err)
	}
	payload, _ := json.Marshal(contracts.DeployPayload{DeploymentID: depID.String()})
	if _, err := q.InsertJob(ctx, db.InsertJobParams{
		Type: string(contracts.JobDeploy), Payload: payload,
		ProjectID: uuid.NullUUID{UUID: t.ProjectID, Valid: true}, RequestedBy: by,
	}); err != nil {
		return fmt.Errorf("insert deploy job: %w", err)
	}
	return tx.Commit(ctx)
}
