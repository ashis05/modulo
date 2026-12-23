package dbmgr

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/agent/internal/deploy"
	"github.com/ashis05/modulo/agent/internal/dockerx"
	"github.com/ashis05/modulo/agent/internal/queue"
	"github.com/ashis05/modulo/agent/internal/runtimenames"
	"github.com/ashis05/modulo/contracts"
	"github.com/jackc/pgx/v5/pgtype"
)

// database_rename: move ONE existing database to the container and
// volume names and the role family the agent is configured with
// (DATABASE_NAME_PREFIX, DATABASE_ROLE_PREFIX). The data is copied, never moved:
// the old container and volume stay (nothing here removes them), so every step before the switch
// can be undone by starting the old container again.
//
//  1. stop the old container (the database is down from here to the end),
//  2. copy the old volume to the new one with a root helper that compares the
//     whole tree (modes, owners, sizes, sha256) afterwards,
//  3. start a new container from the same image, limits and passwords, on the
//     same project network with the slug alias and, for the transition, the old
//     container name as a second alias,
//  4. rename the roles inside (Postgres: through a temporary superuser, because
//     a session cannot rename its own role; the SCRAM passwords stay valid. Redis:
//     the new container's ACL already has the new users) and log in with each,
//  5. in one statement set container_name, volume_name and role_prefix and the
//     status back to ready, then remove the old container (never its volume).
//
// A failure before step 5 removes the new container and the new volume and
// starts the old container again; the row goes back to ready with a message.
//
// Recovery from an interruption (agent restart, lost lock) is RESTART, not
// resume. While the row says 'renaming' the old container may be stopped, and a
// partial copy may exist. Choosing between "finish the rename from the half-done
// state" and "start over" we start over: every step before the switch (5) begins
// by removing what an earlier attempt left under the NEW names (stale container,
// stale copy helpers, stale volume; all carry this database's label or name) and
// then copies again from the untouched old volume, which is only ever read. That
// is idempotent and cannot lose data, whereas trusting a half-written copy would
// have to prove it complete. So a stranded 'renaming' row is recovered by
// queueing database_rename again: reconcile does that (reconcile.go requeue) with
// the requester of the last rename job, and the handler accepts 'renaming'. The
// original volume is never removed, by this code or by its rollback
// (removeRenameVolume refuses it).

// copyDone is what the copy helper prints when both trees are identical.
var copyDoneRe = regexp.MustCompile(`SAME (\d+) files`)

// copyScript copies a volume: copy, then compare type, mode and owner of
// every entry (the size too, except for directories) and the sha256 of every file. busybox find has no -printf, so metadata goes
// through stat. The helper's /tmp is a tmpfs.
const copyScript = `set -eu
cp -a /from/. /to/
# Directories: type, mode, owner (no size: ext4 never shrinks a directory, so a
# long-lived source dir is bigger than its fresh copy). Everything else keeps
# its size. busybox find has no -printf, so metadata goes through stat.
meta() { (cd "$1" && { find . -type d -exec stat -c "%n %F %a %u:%g" {} + ; find . ! -type d -exec stat -c "%n %F %a %u:%g %s" {} + ; } | sort); }
meta /from > /tmp/ma
meta /to > /tmp/mb
(cd /from && find . -type f -exec sha256sum {} + | sort) > /tmp/a
(cd /to   && find . -type f -exec sha256sum {} + | sort) > /tmp/b
if diff /tmp/ma /tmp/mb >/dev/null && diff /tmp/a /tmp/b >/dev/null; then
  echo "SAME $(wc -l < /tmp/a) files, tree meta+sha256 identical"
else
  echo DIFFER
  echo "-- meta (< original, > copy)"; diff /tmp/ma /tmp/mb | head -20 || true
  echo "-- sha256 (< original, > copy)"; diff /tmp/a /tmp/b | head -20 || true
  exit 1
fi`

// renameTarget is the container name, volume name and role family a database
// of this id gets from the configured families.
func (s *Service) renameTarget(row db.Database) (container, volume, rolePrefix string) {
	n := runtimenames.Get()
	if s.NamePrefix != "" {
		n.DatabaseNamePrefix = s.NamePrefix
	}
	if s.RolePrefix != "" {
		n.DatabaseRolePrefix = s.RolePrefix
	}
	short := strings.ReplaceAll(row.ID.String(), "-", "")
	short = short[len(short)-8:]
	return n.DatabaseNamePrefix + "-db-" + short, n.DatabaseNamePrefix + "-dbdata-" + short, n.DatabaseRolePrefix
}

func rolePrefixOf(row db.Database) string {
	if row.RolePrefix == "" {
		return contracts.DefaultRolePrefix
	}
	return row.RolePrefix
}

// HandleRename is the database_rename job. Only a platform admin may queue it.
func (s *Service) HandleRename(ctx context.Context, job db.Job) error {
	ctx, row, unlock, err := s.load(ctx, job, "database_rename")
	if err != nil || unlock == nil {
		return err
	}
	defer unlock()
	// "database.rename" is deliberately not in the role table, so only a
	// platform admin passes (authz.Allowed lets them do everything).
	if err := s.authorize(ctx, job, row, "database.rename"); err != nil {
		return err
	}
	container, volume, rolePrefix := s.renameTarget(row)
	sameNames := row.ContainerName.String == container && row.VolumeName.String == volume
	sameRoles := rolePrefixOf(row) == rolePrefix
	if sameNames && sameRoles {
		s.log().Info("database_rename: already on the configured names, nothing to do", "database_id", row.ID)
		return nil
	}
	if sameNames != sameRoles {
		return queue.Permanent(errors.New("database_rename needs DATABASE_NAME_PREFIX and DATABASE_ROLE_PREFIX to move a database together; one of them already matches"))
	}
	switch row.Status {
	case string(contracts.DatabaseReady), string(contracts.DatabaseError), string(contracts.DatabaseRenaming):
	default:
		return queue.Permanent(fmt.Errorf("the database is %s and cannot be renamed", row.Status))
	}
	if row.SealedPassword == nil || !row.ImageRef.Valid {
		return queue.Permanent(errors.New("the database was never fully created"))
	}
	changed, err := s.transition(ctx, row.ID, str(contracts.DatabaseReady, contracts.DatabaseError, contracts.DatabaseRenaming), contracts.DatabaseRenaming, "")
	if err != nil {
		return err
	}
	if !changed {
		return nil
	}
	if err := s.rename(ctx, job, row, container, volume, rolePrefix); err != nil {
		if ctx.Err() != nil {
			// The agent is stopping: leave the row 'renaming'. The admin runs the job
			// again; every step starts over from the untouched old volume.
			return err
		}
		bg := context.WithoutCancel(ctx)
		s.renameRollback(bg, row, container, volume)
		msg := "Moving to the new name failed. The database is unchanged."
		var se *stepError
		if errors.As(err, &se) {
			msg = "Moving to the new name failed at: " + se.step + ". The database is unchanged."
		}
		_, _ = s.transition(bg, row.ID, str(contracts.DatabaseRenaming), contracts.DatabaseReady, msg)
		s.log().Error("database_rename failed", "database_id", row.ID, "err", err)
		return queue.Permanent(err)
	}
	return nil
}

// renameRollback undoes everything before the switch: the new container and the
// new (labelled) volume go, the old container starts again. It never touches
// the old volume. Errors are logged only: the row is put back regardless.
func (s *Service) renameRollback(ctx context.Context, row db.Database, container, volume string) {
	if container != row.ContainerName.String {
		if err := s.Docker.RemoveKeepVolumes(ctx, container); err != nil {
			s.log().Warn("database_rename: could not remove the new container", "database_id", row.ID, "err", err)
		}
	}
	if volume != row.VolumeName.String {
		if err := s.removeRenameVolume(ctx, row, volume); err != nil {
			s.log().Warn("database_rename: could not remove the new volume", "database_id", row.ID, "err", err)
		}
	}
	if err := s.Docker.StartContainer(ctx, row.ContainerName.String); err != nil {
		s.log().Error("database_rename: could not start the old container again", "database_id", row.ID, "err", err)
	}
}

func (s *Service) rename(ctx context.Context, job db.Job, row db.Database, container, volume, rolePrefix string) error {
	oldName, oldVolume := row.ContainerName.String, row.VolumeName.String
	if container == oldName || volume == oldVolume {
		return queue.Permanent(step("names", errors.New("the new names equal the old ones; nothing may be copied over the original")))
	}
	img, err := ImageFor(row.Kind, row.Version)
	if err != nil {
		return queue.Permanent(step("image", err))
	}
	pw, err := openPasswords(s.Sealer, row)
	if err != nil {
		return step("passwords", err)
	}
	// What the new database must hold: the key count of a Redis database, read
	// while the old container still runs (a stopped one answers nothing).
	var keysBefore string
	if row.Kind == string(contracts.DatabaseRedis) {
		if st, err := s.Docker.InspectState(ctx, oldName); err == nil && st.Running {
			out, err := adminExec(ctx, s.Docker, s.Sealer, row, "DBSIZE\n")
			if err != nil {
				return step("count keys", err)
			}
			keysBefore = strings.TrimSpace(out)
		}
	}

	// 1. A fresh target: a container, copy helper or volume left by an earlier
	// failed or interrupted attempt is ours (named from this database's id, the
	// volume carries its label) and is replaced, never merged into.
	labels := map[string]string{contracts.LabelDatabase: row.ID.String()}
	if err := s.Docker.RemoveKeepVolumes(ctx, container); err != nil {
		return step("remove a stale container", err)
	}
	if err := s.removeCopyHelpers(ctx, row.ID.String()); err != nil {
		return step("remove a stale copy helper", err)
	}
	if err := s.removeRenameVolume(ctx, row, volume); err != nil {
		return step("remove a stale volume", err)
	}
	if err := s.Docker.EnsureVolume(ctx, volume, labels); err != nil {
		return step("volume", err)
	}
	// 2. Room for a second copy, checked while the database still runs.
	if err := s.checkCopySpace(ctx, row.ID.String(), oldVolume, volume); err != nil {
		return err
	}
	// 3. The old container stops (the database is down from here to the end)
	// and the data is copied.
	if err := s.Docker.Stop(ctx, oldName, 30*time.Second); err != nil {
		return step("stop", err)
	}
	if err := s.copyVolume(ctx, row.ID.String(), oldVolume, volume); err != nil {
		return step("copy the data", err)
	}

	// 4. The new container: same image, limits and passwords; new names.
	nrow := row
	nrow.ContainerName = pgtype.Text{String: container, Valid: true}
	nrow.VolumeName = pgtype.Text{String: volume, Valid: true}
	nrow.RolePrefix = rolePrefix
	spec, _, _, err := s.buildChecked(nrow, img, pw)
	if err != nil {
		return queue.Permanent(step("spec", err))
	}
	spec.Aliases = append(spec.Aliases, oldName) // apps and gateways that still use the old name keep working
	if err := s.Docker.PullImage(ctx, spec.Image, dockerx.PullAuth{}); err != nil {
		return step("pull image", err)
	}
	if _, err := s.Docker.InspectImageUser(ctx, spec.Image); err != nil {
		return step("inspect image", err)
	}
	if _, err := s.Docker.CreateAndStart(ctx, spec); err != nil {
		return step("start container", err)
	}

	// 5. Roles.
	switch contracts.DatabaseKind(row.Kind) {
	case contracts.DatabasePostgres:
		// The container's own health check names the NEW admin role, so it is
		// unhealthy until the roles are renamed: wait for the server, not for health.
		if err := s.waitPgReady(ctx, container, contracts.DatabaseRole(row.RolePrefix, "admin")); err != nil {
			return err
		}
		if err := s.renamePgRoles(ctx, container, rolePrefixOf(row), rolePrefix); err != nil {
			return step("rename the roles", err)
		}
		if err := s.checkPgLogins(ctx, container, rolePrefix, pw); err != nil {
			return step("log in with the new roles", err)
		}
	case contracts.DatabaseRedis:
		if err := s.waitHealthy(ctx, container); err != nil {
			return err
		}
		if err := s.initDatabase(ctx, nrow, pw); err != nil {
			return step("log in with the new users", err)
		}
		out, err := adminExec(ctx, s.Docker, s.Sealer, nrow, "DBSIZE\n")
		if err != nil {
			return step("count keys", err)
		}
		if keysBefore != "" && strings.TrimSpace(out) != keysBefore {
			return step("check the data", errors.New("the key count differs from before"))
		}
	}
	if err := s.waitHealthy(ctx, container); err != nil {
		return err
	}

	// 6. The switch, in one statement.
	n, err := s.Store.SwitchDatabaseNames(ctx, db.SwitchDatabaseNamesParams{
		ID: row.ID, ContainerName: container, VolumeName: volume, RolePrefix: rolePrefix,
	})
	if err != nil {
		return step("switch the names", err)
	}
	if n == 0 {
		return step("switch the names", errors.New("the database changed while it was being moved"))
	}
	bg := context.WithoutCancel(ctx)
	// Past the point of no return: a failure from here is logged, never rolled back.
	if err := s.Docker.RemoveKeepVolumes(bg, oldName); err != nil {
		s.log().Warn("database_rename: could not remove the old container (the old volume stays too)", "database_id", row.ID, "container", oldName, "err", err)
	}
	if err := s.setHealth(bg, row.ID, contracts.DatabaseHealthy); err != nil {
		s.log().Warn("database_rename: could not record health", "database_id", row.ID, "err", err)
	}
	if err := s.audit(bg, job, nrow, "database.renamed"); err != nil {
		s.log().Warn("database_rename: could not write the audit entry", "database_id", row.ID, "err", err)
	}
	return nil
}

// helperNames are the one-off containers the rename starts for a database. A run
// that was killed leaves one behind (AutoRemove only fires on a clean exit), and
// the next run would then fail on the name.
func helperNames(id string) (copyName, checkName string) {
	short := strings.ReplaceAll(id, "-", "")
	short = short[len(short)-12:]
	return "modulo-vcopy-" + short, "modulo-vcheck-" + short
}

// removeCopyHelpers force-removes a leftover copy or space-check helper. It keeps
// volumes (RemoveKeepVolumes) and a missing container is success.
func (s *Service) removeCopyHelpers(ctx context.Context, id string) error {
	a, b := helperNames(id)
	for _, n := range []string{a, b} {
		if err := s.Docker.RemoveKeepVolumes(ctx, n); err != nil {
			return err
		}
	}
	return nil
}

// spaceScript prints the source's size and the free space where the new volume
// lives (the Docker data disk), both in 1 KiB blocks.
const spaceScript = `set -eu
echo "USED_KB $(du -sk /from | cut -f1)"
echo "AVAIL_KB $(df -Pk /to | awk 'NR==2 {print $4}')"`

var spaceRe = regexp.MustCompile(`USED_KB (\d+)\s+AVAIL_KB (\d+)`)

// copyMargin is what must stay free beyond the copy itself: a fifth of the data
// and 512 MiB, so the disk is not filled to the brim (the new container, logs and
// other databases keep writing).
func copyNeeded(usedBytes int64) int64 { return usedBytes + usedBytes/5 + 512<<20 }

// checkCopySpace refuses the move, before the database is stopped, when the Docker
// data disk cannot hold a second copy of the source volume plus a margin.
func (s *Service) checkCopySpace(ctx context.Context, id, from, to string) error {
	if err := s.Docker.PullImage(ctx, deploy.ProbeImage, dockerx.PullAuth{}); err != nil {
		return step("pull the copy helper", err)
	}
	_, checkName := helperNames(id)
	code, logs, err := s.Docker.RunOneOff(ctx, dockerx.ContainerSpec{
		Name:  checkName,
		Image: deploy.ProbeImage,
		Cmd:   []string{"sh", "-c", spaceScript},
		// du must read the whole tree whoever owns it: DAC_OVERRIDE only, both
		// volumes read-only, no network.
		User:            "0:0",
		CapDrop:         []string{"ALL"},
		CapAdd:          []string{"DAC_OVERRIDE"},
		NoNewPrivileges: true,
		ReadOnly:        true,
		PidsLimit:       32,
		Memory:          64 << 20,
		NanoCPUs:        500_000_000,
		Network:         "none",
		Labels:          map[string]string{contracts.LabelRole: "volume-copy"},
		LogConfig:       deploy.LogConfig(),
		Mounts:          []dockerx.Mount{{Source: from, Target: "/from", ReadOnly: true}, {Source: to, Target: "/to", ReadOnly: true}},
		AutoRemove:      true,
	})
	if err != nil {
		return step("check the free disk space", err)
	}
	m := spaceRe.FindStringSubmatch(logs)
	if code != 0 || m == nil {
		return step("check the free disk space", errors.New("the space check did not answer"))
	}
	usedKB, _ := strconv.ParseInt(m[1], 10, 64)
	availKB, _ := strconv.ParseInt(m[2], 10, 64)
	need, have := copyNeeded(usedKB*1024), availKB*1024
	if have < need {
		return queue.Permanent(step(fmt.Sprintf("there is not enough free disk space for a second copy (needs about %d MiB, %d MiB free)", need>>20, have>>20),
			errors.New("not enough free disk space")))
	}
	return nil
}

// copyVolume runs the root copy helper and requires an identical, non-empty tree.
func (s *Service) copyVolume(ctx context.Context, id, from, to string) error {
	if err := s.Docker.PullImage(ctx, deploy.ProbeImage, dockerx.PullAuth{}); err != nil {
		return fmt.Errorf("pull the copy helper: %w", err)
	}
	copyName, _ := helperNames(id)
	spec := dockerx.ContainerSpec{
		Name:  copyName,
		Image: deploy.ProbeImage,
		Cmd:   []string{"sh", "-c", copyScript},
		// Root, because the data belongs to the database's own user and must keep
		// its owner and mode. Only the capabilities cp -a needs; no network, a
		// read-only root, both volumes and nothing else.
		User:            "0:0",
		CapDrop:         []string{"ALL"},
		CapAdd:          []string{"CHOWN", "DAC_OVERRIDE", "FOWNER", "FSETID"},
		NoNewPrivileges: true,
		ReadOnly:        true,
		PidsLimit:       64,
		Memory:          256 << 20,
		NanoCPUs:        1_000_000_000,
		Network:         "none",
		Labels:          map[string]string{contracts.LabelRole: "volume-copy"},
		LogConfig:       deploy.LogConfig(),
		Tmpfs:           map[string]string{"/tmp": "size=128m,noexec,nosuid,nodev"},
		Mounts:          []dockerx.Mount{{Source: from, Target: "/from", ReadOnly: true}, {Source: to, Target: "/to"}},
		AutoRemove:      true,
	}
	code, logs, err := s.Docker.RunOneOff(ctx, spec)
	if err != nil {
		return err
	}
	m := copyDoneRe.FindStringSubmatch(logs)
	if code != 0 || m == nil {
		tail := strings.TrimSpace(logs)
		if len(tail) > 1024 {
			tail = "..." + tail[len(tail)-1024:]
		}
		s.log().Error("database_rename: the volume copy check failed", "exit_code", code, "helper_output", tail)
		return fmt.Errorf("the copy is not identical to the original (exit %d): %s", code, tail)
	}
	if n, _ := strconv.Atoi(m[1]); n < 1 {
		return errors.New("the copy holds no files")
	}
	return nil
}

// waitPgReady waits until the server in the new container accepts a connection
// from the old admin role over TCP on loopback (pg_isready).
func (s *Service) waitPgReady(ctx context.Context, container, adminRole string) error {
	deadline := time.Now().Add(s.healthTimeout())
	for {
		code, _, err := s.Docker.Exec(ctx, container, []string{"pg_isready", "-q", "-h", "127.0.0.1", "-U", adminRole, "-d", "postgres"}, nil, nil, 1024)
		if err == nil && code == 0 {
			return nil
		}
		if !time.Now().Before(deadline) {
			return &unhealthyError{msg: "The database did not start in the new container."}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(s.pollEvery()):
		}
	}
}

// renamePgRoles renames <old>_admin, _ro and _rw to <new>_... A session cannot
// rename its own role, so a temporary superuser does it and the new admin drops
// that user again. The script only renames a role that still has the old name and
// whose new name is free, so a second run after a half-done first one completes it.
func (s *Service) renamePgRoles(ctx context.Context, container, oldPrefix, newPrefix string) error {
	tmp := "rn_tmp_" + HammerTag()[:8]
	oldAdmin, newAdmin := contracts.DatabaseRole(oldPrefix, "admin"), contracts.DatabaseRole(newPrefix, "admin")
	var created bool
	for _, u := range []string{oldAdmin, newAdmin} { // an earlier attempt may have got as far as the first rename
		if _, err := pgExecAs(ctx, s.Docker, container, u, "CREATE ROLE "+tmp+" SUPERUSER LOGIN;\n"); err == nil {
			created = true
			break
		}
	}
	if !created {
		return errors.New("could not create the temporary role")
	}
	var b strings.Builder
	b.WriteString("DO $$ BEGIN\n")
	for _, p := range []string{"admin", "ro", "rw"} {
		o, n := contracts.DatabaseRole(oldPrefix, p), contracts.DatabaseRole(newPrefix, p)
		fmt.Fprintf(&b, "IF EXISTS (SELECT FROM pg_catalog.pg_roles WHERE rolname = '%s') AND NOT EXISTS (SELECT FROM pg_catalog.pg_roles WHERE rolname = '%s') THEN ALTER ROLE %s RENAME TO %s; END IF;\n", o, n, o, n)
	}
	b.WriteString("END $$;\n")
	_, renameErr := pgExecAs(ctx, s.Docker, container, tmp, b.String())
	// Whatever happened, the temporary superuser must not stay behind.
	cleanup := func() error {
		for _, u := range []string{newAdmin, oldAdmin} {
			if _, err := pgExecAs(context.WithoutCancel(ctx), s.Docker, container, u, "DROP ROLE IF EXISTS "+tmp+";\n"); err == nil {
				return nil
			}
		}
		return errors.New("could not drop the temporary role")
	}
	dropErr := cleanup()
	if renameErr != nil {
		return renameErr
	}
	if dropErr != nil {
		return dropErr
	}
	out, err := pgExecAs(ctx, s.Docker, container, newAdmin, fmt.Sprintf(
		"\\pset tuples_only on\nSELECT count(*) FROM pg_catalog.pg_roles WHERE rolname IN ('%s', '%s', '%s');\nSELECT count(*) FROM pg_catalog.pg_roles WHERE rolname IN ('%s', '%s', '%s') OR rolname = '%s';\n",
		contracts.DatabaseRole(newPrefix, "admin"), contracts.DatabaseRole(newPrefix, "ro"), contracts.DatabaseRole(newPrefix, "rw"),
		contracts.DatabaseRole(oldPrefix, "admin"), contracts.DatabaseRole(oldPrefix, "ro"), contracts.DatabaseRole(oldPrefix, "rw"), tmp))
	if err != nil {
		return err
	}
	return checkRenamedRoles(out)
}

// checkRenamedRoles reads the two counts from the post-rename query: the three
// new-prefix roles must all exist (3) and no old-prefix role or temporary role
// may be left (0).
func checkRenamedRoles(out string) error {
	f := strings.Fields(out)
	if len(f) != 2 || f[0] != "3" || f[1] != "0" {
		return fmt.Errorf("the roles are not as expected after the rename (output %q, want new=3, old+temp=0)", strings.Join(f, " "))
	}
	return nil
}

// checkPgLogins logs in with the read-only and read-write roles and their saved
// passwords over TCP (the same path the browser helper uses), so a role that no
// longer works is found now and not at the first browse.
func (s *Service) checkPgLogins(ctx context.Context, container, prefix string, pw dbPasswords) error {
	for _, c := range []struct{ purpose, password string }{{"ro", pw.Ro.Value()}, {"rw", pw.Rw.Value()}} {
		// The password goes in on stdin, never in argv or the environment.
		code, _, err := s.Docker.Exec(ctx, container,
			[]string{"sh", "-c", `IFS= read -r PGPASSWORD || exit 2; export PGPASSWORD; exec psql -X -q -tA -h 127.0.0.1 -U "$1" -d app -c "SELECT 1"`,
				"sh", contracts.DatabaseRole(prefix, c.purpose)},
			strings.NewReader(c.password+"\n"), nil, 1024)
		if err != nil || code != 0 {
			return fmt.Errorf("the %s role cannot log in", c.purpose)
		}
	}
	return nil
}
