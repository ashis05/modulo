package releasectl

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/agent/internal/dbmgr"
	"github.com/ashis05/modulo/agent/internal/dockerx"
	"github.com/ashis05/modulo/agent/internal/snapshot"
	"github.com/ashis05/modulo/contracts"
	"github.com/google/uuid"
)

// Exit codes the restore script uses. They carry no text: the script reads
// pg_restore's and psql's stderr (it can name tables and echo data) inside the
// helper and only searches it.
const (
	exitUnavailable    = 41
	exitForeignObjects = 44
)

// restoreScript runs as `sh -c script sh <host>`. The first stdin line is the
// app role's password (the sealed one the dump uses), the rest of stdin is the
// pg_dump custom archive. The password never touches env or argv.
//
// The WHOLE restore runs as the app login, the database owner and a plain
// non-superuser. No session of the restore is ever a superuser, so SQL the app
// planted (a function used by a CHECK, a DEFAULT or a generated column, run while
// the data is copied in) can do nothing the app could not already do. (Logging in
// as the admin role and using pg_restore --role=app would not be enough: that is
// only SET ROLE, so such a function could RESET ROLE and act as the superuser.)
//
//   - Client options outrank anything the app stored on its role or database
//     (a search_path, a read-only setting, a role).
//   - Everything runs in ONE transaction: BEGIN, an ownership check, every schema
//     dropped (pg_restore --clean only drops what the archive names, so a table
//     created after the snapshot would survive), the archive as SQL
//     (pg_restore -f -), then COMMIT. COMMIT is written only if pg_restore exited
//     0; otherwise psql reaches the end of input inside the open transaction and
//     the server rolls it back. A failed restore leaves the previous data in place.
//   - The ownership check refuses a database that holds objects the app role does
//     not own (the app could not drop them). Nothing is changed: exit 44.
//   - The recreated public schema is owned by pg_database_owner, which the app
//     belongs to as the database owner, exactly as in a fresh database.
//
// Tool diagnostics can name tables and echo data, so they stay in the helper's
// memory-backed /tmp, are only searched, and never leave it.
const restoreScript = `IFS= read -r PGPASSWORD || exit 2
export PGPASSWORD PGCONNECT_TIMEOUT=10 PGOPTIONS='-c search_path=pg_catalog -c role=none -c statement_timeout=0 -c lock_timeout=60000 -c idle_in_transaction_session_timeout=0 -c transaction_timeout=0 -c default_transaction_read_only=off'
{
  echo 'BEGIN;'
  echo "DO \$\$ DECLARE me oid := (SELECT oid FROM pg_catalog.pg_roles WHERE rolname = current_user); BEGIN IF EXISTS (SELECT 1 FROM pg_catalog.pg_namespace n WHERE n.nspname NOT LIKE 'pg\\_%' AND n.nspname <> 'information_schema' AND n.nspowner <> me AND NOT (n.nspname = 'public' AND n.nspowner = 'pg_database_owner'::pg_catalog.regrole)) OR EXISTS (SELECT 1 FROM pg_catalog.pg_class c JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace WHERE n.nspname NOT LIKE 'pg\\_%' AND n.nspname <> 'information_schema' AND c.relowner <> me AND NOT EXISTS (SELECT 1 FROM pg_catalog.pg_depend d WHERE d.classid = 'pg_catalog.pg_class'::pg_catalog.regclass AND d.objid = c.oid AND d.deptype = 'e')) OR EXISTS (SELECT 1 FROM pg_catalog.pg_proc p JOIN pg_catalog.pg_namespace n ON n.oid = p.pronamespace WHERE n.nspname NOT LIKE 'pg\\_%' AND n.nspname <> 'information_schema' AND p.proowner <> me AND NOT EXISTS (SELECT 1 FROM pg_catalog.pg_depend d WHERE d.classid = 'pg_catalog.pg_proc'::pg_catalog.regclass AND d.objid = p.oid AND d.deptype = 'e')) OR EXISTS (SELECT 1 FROM pg_catalog.pg_type t JOIN pg_catalog.pg_namespace n ON n.oid = t.typnamespace WHERE n.nspname NOT LIKE 'pg\\_%' AND n.nspname <> 'information_schema' AND t.typowner <> me AND NOT EXISTS (SELECT 1 FROM pg_catalog.pg_depend d WHERE d.classid = 'pg_catalog.pg_type'::pg_catalog.regclass AND d.objid = t.oid AND d.deptype = 'e')) THEN RAISE EXCEPTION 'modulo_foreign_objects'; END IF; END \$\$;"
  echo "DO \$\$ DECLARE r record; BEGIN FOR r IN SELECT nspname FROM pg_catalog.pg_namespace WHERE nspname NOT LIKE 'pg\\_%' AND nspname <> 'information_schema' LOOP EXECUTE pg_catalog.format('DROP SCHEMA %I CASCADE', r.nspname); END LOOP; END \$\$;"
  echo 'CREATE SCHEMA public AUTHORIZATION pg_database_owner;'
  echo 'GRANT USAGE ON SCHEMA public TO PUBLIC;'
  pg_restore --clean --if-exists --no-owner --no-privileges --exit-on-error -f - 2>/tmp/e
  rc=$?
  echo "$rc" >/tmp/rc
  [ "$rc" -eq 0 ] && echo 'COMMIT;'
  exit 0
} | psql -X -q -v ON_ERROR_STOP=1 -h "$1" -p 5432 -U app -d app -f - >/dev/null 2>/tmp/e2
prc=$?
read -r rc </tmp/rc 2>/dev/null || rc=1
if [ "$prc" -eq 0 ] && [ "$rc" -eq 0 ]; then exit 0; fi
grep -q 'modulo_foreign_objects' /tmp/e2 2>/dev/null && exit 44
cat /tmp/e /tmp/e2 2>/dev/null | grep -qE 'could not translate host|Connection refused|could not connect|connection to server|password authentication failed|the database system is' && exit 41
exit 43`

// activeSessionsSQL prints how many other client sessions are connected to the
// app's database. psql runs as the admin role over the container's socket.
const activeSessionsSQL = "\\pset tuples_only on\n\\pset format unaligned\n" +
	"SELECT pg_catalog.count(*) FROM pg_catalog.pg_stat_activity WHERE datname = 'app' AND backend_type = 'client backend' AND pid <> pg_catalog.pg_backend_pid();\n"

const restoreDeadline = 30 * time.Minute

// stoppedApp is an app container the restore stopped and must start again.
type stoppedApp struct{ slug, container string }

// Restore is the release_restore job. Order, and why:
//
//  1. Claim the row; re-check the role; check the snapshot belongs to this app and
//     project and its database is linked to the app; check the Postgres major.
//  2. Take every linked app's deploy lock (and refuse while one has a deploy waiting).
//  3. Open the snapshot: this proves the file is intact and readable BEFORE anything
//     is stopped.
//  4. Stop every app linked to the database, recording each id on the run first.
//     They are started again however the rest ends (the deferred start uses a
//     context that survives cancellation, and runs on a panic too).
//  5. Wait for connections to end.
//  6. Safety copy of the database as it is now (pre_restore). It is taken only now,
//     with the apps stopped, so no write can land between the copy and the stop. If
//     it cannot be made or is skipped, the restore is refused: without it there is
//     no way back.
//  7. Restore as the app login (sealed password on the helper's stdin), in one
//     transaction. No superuser session is involved.
//  8. Start the apps and check each is running.
func (s *Service) Restore(ctx context.Context, job db.Job) error {
	a, err := s.begin(ctx, job, contracts.ReleaseKindRestore)
	if a == nil {
		return err
	}
	status, code := a.restoreSafe(ctx)
	a.finish(ctx, status, nil, code)
	return nil
}

// restoreSafe closes the run (failed, internal) if restore panics. The panic
// unwinds restore's own defers first, so the apps are started again and the locks
// released before this one recovers. The panic value is never logged (it could
// carry data), only its type.
func (a *action) restoreSafe(ctx context.Context) (status contracts.ReleaseRunStatus, code string) {
	defer func() {
		if r := recover(); r != nil {
			a.s.log.Error("restore panicked", "run_id", a.run.ID, "type", fmt.Sprintf("%T", r))
			a.sink.Write("The restore stopped on an internal error")
			status, code = contracts.ReleaseFailed, contracts.ReleaseErrInternal
		}
	}()
	return a.restore(ctx)
}

func (a *action) restore(ctx context.Context) (status contracts.ReleaseRunStatus, code string) {
	s, sink := a.s, a.sink
	fail := func(code string, format string, args ...any) (contracts.ReleaseRunStatus, string) {
		if format != "" {
			sink.Writef(format, args...)
		}
		return contracts.ReleaseFailed, code
	}
	if ok, err := a.allowed(ctx); err != nil {
		s.log.Warn("restore: role check failed", "run_id", a.run.ID, "err", err)
		return fail(contracts.ReleaseErrInternal, "The restore could not check who asked for it")
	} else if !ok {
		return fail(contracts.ReleaseErrNotAllowed, "The person who asked for this no longer has permission to run it")
	}
	if a.app.Status != string(contracts.AppActive) {
		return fail(contracts.ReleaseErrNotFound, "The app is being deleted")
	}
	if s.d.Docker == nil || s.Snaps == nil || s.d.Secrets == nil {
		return fail(contracts.ReleaseErrInternal, "The agent is not set up to run this")
	}
	q := s.d.Q

	// 1. The snapshot, and whose it is.
	if !a.run.SnapshotID.Valid {
		return fail(contracts.ReleaseErrNoSnapshot, "The run names no snapshot")
	}
	snap, err := q.GetSnapshot(ctx, a.run.SnapshotID.UUID)
	if err != nil || snap.Status != string(contracts.SnapshotReady) {
		return fail(contracts.ReleaseErrNoSnapshot, "The snapshot is gone")
	}
	a.extra["snapshot_id"] = snap.ID.String()
	linked, err := q.MigrationsAppLinked(ctx, db.MigrationsAppLinkedParams{AppID: a.app.ID, DatabaseID: snap.DatabaseID, ProjectID: a.run.ProjectID})
	if err != nil {
		return fail(contracts.ReleaseErrInternal, "")
	}
	if snap.ProjectID != a.run.ProjectID || snap.AppID != a.app.ID || !linked {
		return fail(contracts.ReleaseErrNotFound, "That snapshot is not one of this app's")
	}
	row, err := q.GetDatabase(ctx, snap.DatabaseID)
	if err != nil || row.ProjectID != a.run.ProjectID {
		return fail(contracts.ReleaseErrNotFound, "The database is gone")
	}
	a.extra["database"] = row.Slug
	if row.Kind != string(contracts.DatabasePostgres) || row.Status != string(contracts.DatabaseReady) || !row.ImageRef.Valid || row.ImageRef.String == "" || !row.ContainerName.Valid {
		return fail(contracts.ReleaseErrNotFound, "The database is not a running Postgres database")
	}
	major, merr := strconv.Atoi(strings.TrimSpace(row.Version))
	if merr != nil || !snap.PgMajor.Valid || int(snap.PgMajor.Int32) != major {
		return fail(contracts.ReleaseErrPgMajor, "The snapshot is from another Postgres version than this database")
	}
	img, err := dbmgr.ImageFor(row.Kind, row.Version)
	if err != nil {
		return fail(contracts.ReleaseErrInternal, "")
	}

	// 2. Every app linked to the database: its deploy lock for the whole restore.
	apps, err := q.ListAppsLinkedToDatabase(ctx, db.ListAppsLinkedToDatabaseParams{DatabaseID: row.ID, FirstApp: a.app.ID})
	if err != nil {
		return fail(contracts.ReleaseErrInternal, "")
	}
	ids := make([]uuid.UUID, 0, len(apps))
	for _, ap := range apps {
		ids = append(ids, ap.ID)
	}
	// Locks are taken in id order so two restores never deadlock.
	sorted := append([]uuid.UUID(nil), ids...)
	sortUUIDs(sorted)
	lctx, unlock, ok, err := a.lockApps(ctx, sorted)
	if err != nil {
		s.log.Warn("restore: lock failed", "run_id", a.run.ID, "err", err)
		return fail(contracts.ReleaseErrInternal, "")
	}
	if !ok {
		return fail(contracts.ReleaseErrBusy, "A deploy of one of the apps that use this database is running or queued. Try again when it has finished")
	}
	defer unlock()
	ctx = lctx

	// 3. Prove the file before anything is stopped.
	sink.Writef("==> Checking the snapshot of %s", row.Slug)
	opened, err := s.Snaps.Open(ctx, snap.ID)
	if err != nil {
		return fail(snapshotCode(err), "The snapshot could not be read (%s)", snapshotCode(err))
	}
	defer opened.Reader.Close()
	if opened.ID != snap.ID || opened.DatabaseID != snap.DatabaseID || opened.AppID != a.app.ID || opened.ProjectID != a.run.ProjectID {
		return fail(contracts.ReleaseErrNotFound, "That snapshot is not one of this app's")
	}

	// The app's password, the way the dump opens it. Registered with the sink before
	// anything can print it.
	pw, err := s.d.Secrets.OpenSealed(row.SealedPassword, row.KeyID.String)
	if err != nil {
		return fail(contracts.ReleaseErrInternal, "The database login could not be prepared")
	}
	sink.AddSecret(pw.Value())

	// 4. Stop every app linked to the database; start them again whatever happens.
	var stopped []stoppedApp
	defer func() {
		if len(stopped) == 0 {
			return
		}
		c, cancel := bg(ctx, 5*time.Minute)
		defer cancel()
		if !s.startApps(c, sink, stopped) && status == contracts.ReleaseSucceeded {
			status, code = contracts.ReleaseFailed, contracts.ReleaseErrAppStart
		}
	}()
	for _, ap := range apps {
		if !ap.ContainerName.Valid || ap.ContainerName.String == "" {
			continue
		}
		st, err := s.d.Docker.InspectState(ctx, ap.ContainerName.String)
		if err != nil || !st.Exists || !st.Running {
			continue
		}
		sink.Writef("==> Stopping %s", ap.Slug)
		// Recorded before the call: a stop that fails half way still gets a start,
		// and the startup recovery starts exactly these apps.
		stopped = append(stopped, stoppedApp{slug: ap.Slug, container: ap.ContainerName.String})
		rc, rcancel := bg(ctx, 15*time.Second)
		rerr := s.d.Q.AppendRestoreStopped(rc, db.AppendRestoreStoppedParams{ID: a.run.ID, AppID: ap.ID})
		rcancel()
		if rerr != nil {
			s.log.Warn("restore: could not record a stopped app", "run_id", a.run.ID)
		}
		if err := s.d.Docker.Stop(ctx, ap.ContainerName.String, orDefault(s.StopTimeout, 20*time.Second)); err != nil {
			if ctx.Err() != nil {
				return contracts.ReleaseCancelled, contracts.ReleaseErrCancelled
			}
			return fail(contracts.ReleaseErrInternal, "%s could not be stopped, so nothing was restored", ap.Slug)
		}
	}
	a.extra["apps_stopped"] = len(stopped)

	// 5. No client sessions left.
	if !s.waitNoSessions(ctx, row) {
		if ctx.Err() != nil {
			return contracts.ReleaseCancelled, contracts.ReleaseErrCancelled
		}
		return fail(contracts.ReleaseErrDbInUse, "Connections to the database did not end, so nothing was restored")
	}

	// 6. The way back, taken with nothing writing any more.
	sink.Write("==> Saving a copy of the current data first")
	safety, err := s.Snaps.TakeForRestore(ctx, a.run.ID, a.app.ID, row.ID)
	if err != nil || !safety.Ready() {
		if ctx.Err() != nil {
			return contracts.ReleaseCancelled, contracts.ReleaseErrCancelled
		}
		return fail(contracts.ReleaseErrSafetyCopy, "The copy of the current data could not be saved, so nothing was restored")
	}
	a.extra["safety_snapshot_id"] = safety.ID.String()
	sink.Writef("Saved a copy of the current data (%s)", snapshot.HumanBytes(safety.Bytes))

	sink.Writef("==> Restoring %s from the snapshot", row.Slug)
	name := "modulo-restore-" + strings.ReplaceAll(a.run.ID.String(), "-", "")[:20]
	spec := dockerx.DumpHelperSpec(name, row.ImageRef.String, img.User, dockerx.NetworkName(row.ProjectID.String()),
		[]string{"sh", "-c", restoreScript, "sh", row.Slug})
	if p := dockerx.DumpHelperHardeningProblems(spec); len(p) > 0 {
		return fail(contracts.ReleaseErrInternal, "Internal error: the restore helper settings were not hardened")
	}
	deadline := orDefault(s.RestoreDeadline, restoreDeadline)
	exit, runErr := s.d.Docker.RunOneShotStream(ctx, spec, io.MultiReader(strings.NewReader(pw.Value()+"\n"), opened.Reader), io.Discard, deadline)
	switch {
	case runErr == nil && exit == 0:
		sink.Writef("The database %s is back to how it was in the snapshot", row.Slug)
		return contracts.ReleaseSucceeded, ""
	case runErr == nil && exit == exitForeignObjects:
		return fail(contracts.ReleaseErrForeignObjects, "The database holds objects that the app role does not own, so it cannot be replaced. Nothing was changed")
	case runErr == nil && exit == exitUnavailable:
		return fail(contracts.ReleaseErrRestoreFailed, "The restore helper could not log in to the database as the app. The previous data is still in place")
	case runErr == nil:
		return fail(contracts.ReleaseErrRestoreFailed, "pg_restore failed. The previous data is still in place")
	case ctx.Err() != nil:
		sink.Write("The restore was interrupted. The previous data is still in place")
		return contracts.ReleaseCancelled, contracts.ReleaseErrCancelled
	case errors.Is(runErr, dockerx.ErrOneShotDeadline):
		sink.Writef("The restore did not finish within %d minutes and was stopped. The previous data is still in place", int(deadline/time.Minute))
		return contracts.ReleaseTimedOut, contracts.ReleaseErrTimedOut
	default:
		s.log.Warn("restore: the helper could not run", "run_id", a.run.ID, "err", fmt.Sprint(runErr))
		return fail(contracts.ReleaseErrRestoreFailed, "The restore helper could not run. The previous data is still in place")
	}
}

// snapshotCode is the fixed code of an error from the snapshot package.
func snapshotCode(err error) string {
	var se *snapshot.Error
	if errors.As(err, &se) {
		switch se.Code {
		case contracts.ReleaseErrNoSnapshot, contracts.ReleaseErrSnapshotCorrupt, contracts.ReleaseErrKeyMismatch:
			return se.Code
		}
	}
	return contracts.ReleaseErrInternal
}

// waitNoSessions waits (bounded) until no client session is connected to the
// app's database. The apps are stopped, so this is for a browser or desktop session
// that has not closed yet. It never ends anyone's session.
func (s *Service) waitNoSessions(ctx context.Context, row db.Database) bool {
	deadline := time.Now().Add(orDefault(s.ConnWait, 30*time.Second))
	poll := orDefault(s.ConnPoll, time.Second)
	for {
		out, err := dbmgr.AdminExec(ctx, s.d, row, activeSessionsSQL)
		if err == nil {
			if n, perr := strconv.Atoi(strings.TrimSpace(out)); perr == nil && n == 0 {
				return true
			}
		}
		if ctx.Err() != nil || time.Now().After(deadline) {
			return false
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(poll):
		}
	}
}

// startApps starts the containers again and waits for each to be running. It
// returns false if any did not come back. Every app is tried even if one fails.
func (s *Service) startApps(ctx context.Context, sink interface{ Writef(string, ...any) }, apps []stoppedApp) bool {
	all := true
	for _, ap := range apps {
		if err := s.d.Docker.StartContainer(ctx, ap.container); err != nil {
			sink.Writef("%s could not be started again", ap.slug)
			all = false
			continue
		}
		if !s.waitRunning(ctx, ap.container) {
			sink.Writef("%s did not stay running after it was started again", ap.slug)
			all = false
			continue
		}
		sink.Writef("Started %s again", ap.slug)
	}
	return all
}

func (s *Service) waitRunning(ctx context.Context, name string) bool {
	end := time.Now().Add(orDefault(s.StartWait, 30*time.Second))
	for {
		if st, err := s.d.Docker.InspectState(ctx, name); err == nil && st.Exists && st.Running {
			return true
		}
		if time.Now().After(end) || ctx.Err() != nil {
			return false
		}
		time.Sleep(200 * time.Millisecond)
	}
}
