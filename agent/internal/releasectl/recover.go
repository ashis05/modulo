package releasectl

import (
	"context"
	"log/slog"
	"strings"
	"time"

	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/agent/internal/deps"
	"github.com/ashis05/modulo/contracts"
)

// Recover runs once at agent start, before the worker takes jobs. Nothing is
// running yet, so a rollback or restore run still marked running belongs to a
// process that died. Each is closed failed with the code "interrupted", which
// frees the app's one-action slot (the unique index), and:
//
//   - a rollback run: its container is removed by the startup sweep of one-shots
//     (it carries the one-shot tag). Nothing else to undo: the app was never stopped.
//   - a restore run, which may have died anywhere between "apps stopped" and "apps
//     started": (1) the restore helper container is removed by name, so a restore that
//     outlived the agent cannot go on writing while the apps start; (2) exactly the
//     apps the run recorded as stopped (release_runs.apps_stopped) are started again,
//     if their container exists and is not running. An app the restore did not stop
//     (one an admin stopped by hand) stays stopped. pg_restore ran in one
//     transaction, so the data is either the old data or the snapshot, never half of
//     each. A restore that was interrupted before the helper started changed nothing.
//
// Queued rows are left alone: their job is still in the queue and runs normally.
// Errors are logged with fixed text and never stop the agent from starting.
func Recover(ctx context.Context, d deps.Deps) {
	if d.Q == nil {
		return
	}
	rows, err := d.Q.FailRunningReleaseActions(ctx)
	if err != nil {
		if ctx.Err() == nil && d.Log != nil {
			d.Log.Warn("rollback and restore recovery failed")
		}
		return
	}
	if d.Docker == nil {
		return
	}
	for _, r := range rows {
		if r.Kind != string(contracts.ReleaseKindRestore) {
			continue
		}
		recoverRestore(ctx, d, r)
	}
}

func recoverRestore(ctx context.Context, d deps.Deps, r db.FailRunningReleaseActionsRow) {
	c, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Minute)
	defer cancel()
	log := d.Log
	if log == nil {
		log = slog.Default()
	}
	log.Warn("a restore was interrupted by an agent restart; starting its apps again", "run_id", r.ID)
	if err := d.Docker.Remove(c, "modulo-restore-"+strings.ReplaceAll(r.ID.String(), "-", "")[:20]); err != nil {
		log.Warn("could not remove a leftover restore helper", "run_id", r.ID)
	}
	for _, id := range r.AppsStopped {
		name, err := d.Q.GetAppLiveContainer(c, id)
		if err != nil || !name.Valid || name.String == "" {
			continue
		}
		st, err := d.Docker.InspectState(c, name.String)
		if err != nil || !st.Exists || st.Running {
			continue
		}
		if err := d.Docker.StartContainer(c, name.String); err != nil {
			log.Warn("could not start an app again after an interrupted restore", "app_id", id)
		}
	}
}
