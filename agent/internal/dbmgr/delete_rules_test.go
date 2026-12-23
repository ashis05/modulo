package dbmgr

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/ashis05/modulo/agent/internal/dockerx"
	"github.com/ashis05/modulo/agent/internal/queue"
	"github.com/ashis05/modulo/contracts"
	"github.com/google/uuid"
)

// A user who was removed from the project after the job was queued has no
// membership row and is not a platform admin: every job type refuses them.
func TestRemovedMemberIsRefusedAtRunTime(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t, "postgres", "18")
	_ = f.svc.HandleCreate(ctx, f.job(contracts.JobDatabaseCreate))
	f.st.row.Status = "deleting"
	f.st.hasRole = false // membership gone
	for name, run := range map[string]func() error{
		"delete":  func() error { return f.svc.HandleDelete(ctx, f.job(contracts.JobDatabaseDelete)) },
		"restart": func() error { return f.svc.HandleRestart(ctx, f.job(contracts.JobDatabaseRestart)) },
	} {
		if err := run(); err == nil || !queue.IsPermanent(err) {
			t.Fatalf("%s by a removed member: %v", name, err)
		}
	}
	if f.st.deleted || f.count("Remove") != 0 {
		t.Fatal("a refused job touched data")
	}
}

// Deleting a database frees the project network only when nothing else uses it.
func TestDeleteKeepsTheNetworkWhileAnAppUsesIt(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t, "postgres", "18")
	_ = f.svc.HandleCreate(ctx, f.job(contracts.JobDatabaseCreate))
	net := dockerx.NetworkName(f.row.ProjectID.String())
	f.dk.Containers["modulo-app-x"] = &dockerx.FakeContainer{ID: "app", Running: true, Networks: map[string]bool{net: true},
		Spec: dockerx.ContainerSpec{Labels: map[string]string{
			contracts.LabelProject: f.row.ProjectID.String(), contracts.LabelApp: "a1"}}}
	f.st.row.Status = "deleting"
	if err := f.svc.HandleDelete(ctx, f.job(contracts.JobDatabaseDelete)); err != nil {
		t.Fatal(err)
	}
	if _, ok := f.dk.Networks[net]; !ok || f.st.cleared {
		t.Fatalf("network freed while an app uses it: networks=%v cleared=%v", f.dk.Networks, f.st.cleared)
	}
	if _, ok := f.dk.Volumes[f.row.VolumeName.String]; ok || !f.st.deleted {
		t.Fatal("the database itself was not deleted")
	}
}

// A requester who was blocked, or lost their allow rule, after the job was
// queued is refused by every job type, platform admins included. A failed gate
// query is a retryable error and does nothing.
func TestBlockedRequesterIsRefusedAtRunTime(t *testing.T) {
	ctx := context.Background()
	for name, set := range map[string]func(f *fixture){
		"blocked":            func(f *fixture) { f.st.gate = "block" },
		"allow rule removed": func(f *fixture) { f.st.gate = "none" },
		"blocked admin":      func(f *fixture) { f.st.gate, f.st.admin = "block", true },
		"admin without rule": func(f *fixture) { f.st.gate, f.st.admin = "none", true },
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, "postgres", "18")
			_ = f.svc.HandleCreate(ctx, f.job(contracts.JobDatabaseCreate))
			f.st.row.Status = "deleting"
			set(f)
			for jn, run := range map[string]func() error{
				"delete":  func() error { return f.svc.HandleDelete(ctx, f.job(contracts.JobDatabaseDelete)) },
				"restart": func() error { return f.svc.HandleRestart(ctx, f.job(contracts.JobDatabaseRestart)) },
			} {
				if err := run(); err == nil || !queue.IsPermanent(err) {
					t.Fatalf("%s: %v", jn, err)
				}
			}
			if f.st.deleted || f.count("Remove") != 0 {
				t.Fatal("a refused job touched data")
			}
		})
	}
	t.Run("create by a blocked requester", func(t *testing.T) {
		f := newFixture(t, "postgres", "18")
		f.st.gate = "block"
		if err := f.svc.HandleCreate(ctx, f.job(contracts.JobDatabaseCreate)); err == nil || !queue.IsPermanent(err) {
			t.Fatalf("create: %v", err)
		}
		if f.count("CreateAndStart") != 0 {
			t.Fatal("a refused create started a container")
		}
	})
	t.Run("query error", func(t *testing.T) {
		f := newFixture(t, "postgres", "18")
		_ = f.svc.HandleCreate(ctx, f.job(contracts.JobDatabaseCreate))
		f.st.row.Status = "deleting"
		f.st.gateErr = errors.New("db down")
		err := f.svc.HandleDelete(ctx, f.job(contracts.JobDatabaseDelete))
		if err == nil || queue.IsPermanent(err) || f.st.deleted {
			t.Fatalf("want a retryable error and no deletion: %v deleted=%v", err, f.st.deleted)
		}
	})
	t.Run("allowed admin without membership passes", func(t *testing.T) {
		f := newFixture(t, "postgres", "18")
		_ = f.svc.HandleCreate(ctx, f.job(contracts.JobDatabaseCreate))
		f.st.row.Status = "deleting"
		f.st.hasRole, f.st.admin = false, true
		if err := f.svc.HandleDelete(ctx, f.job(contracts.JobDatabaseDelete)); err != nil {
			t.Fatal(err)
		}
	})
}

// RemoveRestoreScratch removes exactly the scratch database it is told
// about: the same project and slug, and nothing else.
func TestRemoveRestoreScratch(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t, "postgres", "18")
	f.row.Slug = "main-db-restore-aaaaaaaa"
	f.st.row.Slug = f.row.Slug
	_ = f.svc.HandleCreate(ctx, f.job(contracts.JobDatabaseCreate))
	actor := f.job(contracts.JobDatabaseDelete).RequestedBy
	f.st.hasRole = false // no role needed: it is the agent's own cleanup

	for name, c := range map[string]struct {
		project uuid.UUID
		slug    string
	}{
		"another project": {uuid.New(), f.row.Slug},
		"another slug":    {f.row.ProjectID, "main-db"},
	} {
		if err := f.svc.RemoveRestoreScratch(ctx, f.row.ID, c.project, c.slug, actor); err == nil {
			t.Fatalf("%s: removed", name)
		}
		if f.st.deleted || f.count("Remove") != 0 || f.st.snapshot().Status == "deleting" {
			t.Fatalf("%s: a refused removal touched the database", name)
		}
	}
	if err := f.svc.RemoveRestoreScratch(ctx, f.row.ID, f.row.ProjectID, f.row.Slug, actor); err != nil {
		t.Fatal(err)
	}
	if !f.st.deleted || f.count("Remove") != 1 {
		t.Fatal("the scratch database was not removed")
	}
	if _, ok := f.dk.Volumes[f.row.VolumeName.String]; ok {
		t.Error("the volume is still there")
	}
	var audited bool
	for _, a := range f.st.audits {
		audited = audited || (a.Action == "database.deleted" && strings.Contains(string(a.Metadata), "restore_scratch"))
	}
	if !audited {
		t.Error("no database.deleted audit entry")
	}
	// Already gone is success.
	if err := f.svc.RemoveRestoreScratch(ctx, f.row.ID, f.row.ProjectID, f.row.Slug, actor); err != nil {
		t.Fatal(err)
	}
}
