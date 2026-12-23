// Package handlers is the one place that maps job types to handlers.
package handlers

import (
	"context"
	"fmt"
	"github.com/ashis05/modulo/agent/internal/snapshot"

	"github.com/ashis05/modulo/agent/internal/backup"
	"github.com/ashis05/modulo/agent/internal/build"
	"github.com/ashis05/modulo/agent/internal/cfaccount"
	"github.com/ashis05/modulo/agent/internal/configsync"
	"github.com/ashis05/modulo/agent/internal/cratebrowser"
	"github.com/ashis05/modulo/agent/internal/cratemgr"
	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/agent/internal/dbaccess"
	"github.com/ashis05/modulo/agent/internal/dbbrowser"
	"github.com/ashis05/modulo/agent/internal/dbdump"
	"github.com/ashis05/modulo/agent/internal/dbmgr"
	"github.com/ashis05/modulo/agent/internal/deps"
	"github.com/ashis05/modulo/agent/internal/domains"
	"github.com/ashis05/modulo/agent/internal/events"
	obshandler "github.com/ashis05/modulo/agent/internal/obs/handler"
	"github.com/ashis05/modulo/agent/internal/obs/tail"
	"github.com/ashis05/modulo/agent/internal/prune"
	"github.com/ashis05/modulo/agent/internal/queue"
	"github.com/ashis05/modulo/agent/internal/releasectl"
	"github.com/ashis05/modulo/agent/internal/retention"
	"github.com/ashis05/modulo/contracts"
)

// New returns the dispatcher. To add a job type, register it here.
func New(d deps.Deps) queue.Handlers { return NewWith(d, backup.New(d)) }

// NewWith is New with the backup service built by the caller, so the agent can
// register backup schedule sources on the same instance the job runs on.
func NewWith(d deps.Deps, backups *backup.Service) queue.Handlers {
	if d.Gate == nil {
		d.Gate = &deps.Gate{}
	}
	rt, router, notifier := newDeployRuntime(d) // deploy and reconcile
	domSvc := newDomainService(d)               // custom domains (Mode 1)
	cfSvc := newCfAccounts(d, domSvc)           // connected Cloudflare accounts (Mode 2)
	dbSvc := newDatabaseService(d)              // managed databases
	dbDump := dbdump.New(d)                     // SQL dump download
	dbSvc.Final = backups                       // a delete takes a final backup first
	dbBrowser := dbbrowser.New(d)               // database browser
	obsQuery := obshandler.New(d)               // observability queries
	if backups.Scratch == nil {
		backups.Scratch = dbSvc // a failed restore removes its own empty scratch database
	}
	crates := cratemgr.New(d)                   // crates (Garage)
	crateBrowser := cratebrowser.New(d, crates) // crate file browser
	rel := releasectl.New(d)                    // undo last migration, restore a snapshot
	rel.Snaps, rel.Env = snapshot.New(d), rt.Env()
	return queue.Handlers{
		string(contracts.JobNoop):            func(_ context.Context, job db.Job) error { d.Log.Info("noop job", "job_id", job.ID); return nil },
		string(contracts.JobGithubEvent):     events.Handler(d),
		string(contracts.JobBuild):           build.Handler(d),
		string(contracts.JobPruneBuildCache): prune.Handler(d, prune.BuildKit{Addr: d.BuildKitAddr}),

		// Deploy runtime, image pruning and app delete.
		string(contracts.JobDeploy):        rt.Deploy,
		string(contracts.JobReconcile):     withReconcileHooks(rt.Reconcile, d.Log, reconcileHooks(d, domSvc, cfSvc)...),
		string(contracts.JobPruneRegistry): retention.Handler(d, d.Docker),
		string(contracts.JobDeleteApp):     newAppDelete(d, router, notifier, domSvc).Handle,

		// Custom domains and connected Cloudflare accounts.
		string(contracts.JobDomainAdd):      domSvc.Add,
		string(contracts.JobDomainVerify):   domSvc.Verify,
		string(contracts.JobDomainRemove):   domSvc.Remove,
		string(contracts.JobCfConnect):      cfSvc.Connect,
		string(contracts.JobCfDisconnect):   cfSvc.Disconnect,
		string(contracts.JobCfTunnelRename): cfSvc.RenameTunnel,

		// Managed databases.
		string(contracts.JobDatabaseCreate):  dbSvc.Handlers(contracts.JobDatabaseCreate),
		string(contracts.JobDatabaseRestart): dbSvc.Handlers(contracts.JobDatabaseRestart),
		string(contracts.JobDatabaseDelete):  dbSvc.Handlers(contracts.JobDatabaseDelete),
		string(contracts.JobDatabaseRotate):  dbSvc.Handlers(contracts.JobDatabaseRotate),
		string(contracts.JobDatabaseRename):  dbSvc.Handlers(contracts.JobDatabaseRename),
		string(contracts.JobDatabaseUsage):   notImplemented(contracts.JobDatabaseUsage),
		string(contracts.JobDbRead):          dbBrowser.Read,
		string(contracts.JobDbWrite):         dbBrowser.Write,
		string(contracts.JobMigrationsRead):  dbBrowser.Migrations,
		// Desktop access (separable from the rest).
		string(contracts.JobDbAccessLogin):  dbaccess.Handler(d, contracts.JobDbAccessLogin),
		string(contracts.JobDbAccessOpen):   dbaccess.Handler(d, contracts.JobDbAccessOpen),
		string(contracts.JobDbAccessClose):  dbaccess.Handler(d, contracts.JobDbAccessClose),
		string(contracts.JobDbAccessRemove): dbaccess.Handler(d, contracts.JobDbAccessRemove),
		string(contracts.JobDbAccessReap):   dbaccess.Handler(d, contracts.JobDbAccessReap),

		// Observability.
		string(contracts.JobLogsQuery):    obsQuery.LogsQuery,
		string(contracts.JobMetricsQuery): obsQuery.MetricsQuery,
		string(contracts.JobLogsTail):     tail.New(d).Handle,

		// Backups.
		string(contracts.JobBackupTest):       backups.Test,
		string(contracts.JobBackupRun):        backups.Run,
		string(contracts.JobBackupPrune):      backups.Prune,
		string(contracts.JobBackupSchedule):   backups.Schedule.Handle, // 5 minute tick; sources register on backups.Schedule
		string(contracts.JobBackupRestore):    backups.Restore,
		string(contracts.JobDbDump):           dbDump.Handle,
		string(contracts.JobBackupPrefixMove): backups.PrefixMove,
		string(contracts.JobSystemBackupRun):  backups.SystemRun,
		string(contracts.JobSystemBackupTest): backups.SystemTest,

		// modulo.yml v2 and approvals.
		string(contracts.JobConfigSync):  configsync.New(d).Handle,
		string(contracts.JobChangeApply): newChangeApply(d).Handle,

		// Rollbacks.
		string(contracts.JobReleaseRollback): rel.Rollback,
		string(contracts.JobReleaseRestore):  rel.Restore,

		// Crates.
		string(contracts.JobCrateCreate):    crates.Handlers(contracts.JobCrateCreate),
		string(contracts.JobCrateDelete):    crates.Handlers(contracts.JobCrateDelete),
		string(contracts.JobCrateLink):      crates.Handlers(contracts.JobCrateLink),
		string(contracts.JobCrateUnlink):    crates.Handlers(contracts.JobCrateUnlink),
		string(contracts.JobCrateRotate):    crates.Handlers(contracts.JobCrateRotate),
		string(contracts.JobCrateUsage):     crates.Handlers(contracts.JobCrateUsage),
		string(contracts.JobCrateReconcile): crates.Handlers(contracts.JobCrateReconcile),
		string(contracts.JobCrateRead):      crateBrowser.Read,
		string(contracts.JobCrateWrite):     crateBrowser.Write,
	}
}

// reconcileHooks lists what runs after the deploy reconcile.
func reconcileHooks(d deps.Deps, domSvc *domains.Service, cfSvc *cfaccount.Service) []ReconcileHook {
	return []ReconcileHook{
		{Name: "domain", Run: domSvc.Reconcile},
		{Name: "Cloudflare account", Run: cfSvc.Reconcile},
		{Name: "database", Run: func(ctx context.Context) error { return dbmgr.Reconcile(ctx, d) }},
		{Name: "desktop access", Run: func(ctx context.Context) error { return dbaccess.Reconcile(ctx, d) }},
	}
}

// notImplemented is the placeholder for a registered job type with no handler
// yet, so a stray job fails loudly instead of hanging.
func notImplemented(t contracts.JobType) queue.Handler {
	return func(_ context.Context, job db.Job) error {
		return fmt.Errorf("job type %q is not implemented yet (job %d)", t, job.ID)
	}
}

// newDatabaseService builds the managed-database lifecycle. dbaccess
// imports dbmgr, so the revoker is wired here.
func newDatabaseService(d deps.Deps) *dbmgr.Service {
	s := dbmgr.NewService(d)
	s.Revoker = dbaccessRevoker{d: d}
	s.Snapshots = snapshot.New(d)
	return s
}

type dbaccessRevoker struct{ d deps.Deps }

func (r dbaccessRevoker) RevokeAllForDatabase(ctx context.Context, databaseID string) error {
	return dbaccess.RevokeAllForDatabase(ctx, r.d, databaseID)
}
