package handlers

import (
	"context"
	"strings"
	"testing"

	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/agent/internal/deps"
	"github.com/ashis05/modulo/contracts"
)

// Every job type the panel or the agent can queue has a handler, so none hangs.
func TestAllJobTypesRegistered(t *testing.T) {
	h := New(deps.Deps{})
	for _, typ := range contracts.CrateJobTypes {
		if h[string(typ)] == nil {
			t.Errorf("no handler for %q", typ)
		}
	}
	for _, typ := range []contracts.JobType{
		contracts.JobNoop, contracts.JobGithubEvent, contracts.JobBuild, contracts.JobPruneBuildCache,
		contracts.JobDeploy, contracts.JobDeleteApp, contracts.JobPruneRegistry, contracts.JobReconcile,
		contracts.JobDomainAdd, contracts.JobDomainVerify, contracts.JobDomainRemove, contracts.JobCfConnect, contracts.JobCfDisconnect,
		contracts.JobDatabaseCreate, contracts.JobDatabaseRestart, contracts.JobDatabaseDelete, contracts.JobDatabaseRotate,
		contracts.JobDatabaseUsage, contracts.JobDbRead, contracts.JobDbWrite, contracts.JobMigrationsRead,
		contracts.JobDbAccessLogin, contracts.JobDbAccessOpen, contracts.JobDbAccessClose, contracts.JobDbAccessRemove, contracts.JobDbAccessReap,
		contracts.JobBackupTest, contracts.JobBackupRun, contracts.JobBackupPrune, contracts.JobBackupSchedule, contracts.JobBackupRestore,
		contracts.JobDbDump, contracts.JobSystemBackupRun, contracts.JobSystemBackupTest,
		contracts.JobDatabaseRename, contracts.JobBackupPrefixMove, contracts.JobCfTunnelRename,
		contracts.JobReleaseRollback, contracts.JobReleaseRestore,
	} {
		if h[string(typ)] == nil {
			t.Errorf("no handler for %q", typ)
		}
	}
}

func TestNotImplementedFailsLoudly(t *testing.T) {
	err := notImplemented(contracts.JobDeploy)(context.Background(), db.Job{ID: 7})
	if err == nil || !strings.Contains(err.Error(), "not implemented") {
		t.Fatalf("err = %v", err)
	}
}

func TestReconcileHooksRunAfterDeployAndNeverFailTheJob(t *testing.T) {
	var order []string
	base := func(context.Context, db.Job) error { order = append(order, "deploy"); return nil }
	h := withReconcileHooks(base, nil,
		ReconcileHook{Name: "a", Run: func(context.Context) error { order = append(order, "a"); return context.DeadlineExceeded }},
		ReconcileHook{Name: "b", Run: func(context.Context) error { order = append(order, "b"); return nil }},
	)
	if err := h(context.Background(), db.Job{}); err != nil {
		t.Fatalf("a hook error must not fail the job: %v", err)
	}
	if strings.Join(order, ",") != "deploy,a,b" {
		t.Fatalf("order %v", order)
	}
}
