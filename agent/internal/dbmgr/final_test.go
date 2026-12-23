package dbmgr

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/agent/internal/queue"
	"github.com/ashis05/modulo/contracts"
	"github.com/google/uuid"
)

// The final backup comes before anything is stopped, a failed one stops the
// delete, and the skip path is the owner's explicit choice.

type fakeFinal struct {
	dk      *callLog
	applies bool
	code    string
	err     error
	taken   int
	id      uuid.UUID
}

// callLog is the Fake docker's call list: the fake final writes into it, so the
// test sees one ordered event log.
type callLog struct{ add func(string) }

func (ff *fakeFinal) FinalApplies(context.Context, db.Database) (bool, error) {
	return ff.applies, nil
}

func (ff *fakeFinal) TakeFinal(context.Context, db.Job, db.Database) (uuid.UUID, string, error) {
	ff.taken++
	ff.dk.add("FINAL_BACKUP")
	return ff.id, ff.code, ff.err
}

func finalFixture(t *testing.T, ff *fakeFinal) *fixture {
	t.Helper()
	ctx := context.Background()
	f := newFixture(t, "postgres", "18")
	if err := f.svc.HandleCreate(ctx, f.job(contracts.JobDatabaseCreate)); err != nil {
		t.Fatal(err)
	}
	f.st.row.Status = "deleting"
	ff.dk = &callLog{add: func(s string) { f.dk.Calls = append(f.dk.Calls, s) }}
	if ff.id == uuid.Nil {
		ff.id = uuid.New()
	}
	f.svc.Final = ff
	return f
}

func (f *fixture) deleteJob(skip bool) db.Job {
	j := f.job(contracts.JobDatabaseDelete)
	p := contracts.DatabaseDeletePayload{DatabaseID: f.row.ID.String()}
	if skip {
		p.FinalBackup = contracts.FinalBackupSkip
	}
	j.Payload, _ = json.Marshal(p)
	return j
}

func (f *fixture) auditFor(action string) *db.InsertAuditParams {
	for i := range f.st.audits {
		if f.st.audits[i].Action == action {
			return &f.st.audits[i]
		}
	}
	return nil
}

func index(calls []string, prefix string) int {
	for i, c := range calls {
		if c == prefix || strings.HasPrefix(c, prefix+" ") {
			return i
		}
	}
	return -1
}

func TestFinalBackupComesBeforeStop(t *testing.T) {
	ff := &fakeFinal{applies: true}
	f := finalFixture(t, ff)
	if err := f.svc.HandleDelete(context.Background(), f.deleteJob(false)); err != nil {
		t.Fatal(err)
	}
	fin, stop, rm, vol := index(f.dk.Calls, "FINAL_BACKUP"), index(f.dk.Calls, "Stop"), index(f.dk.Calls, "Remove"), index(f.dk.Calls, "RemoveVolume")
	if fin < 0 || stop < 0 || !(fin < stop && stop < rm && rm < vol) {
		t.Fatalf("order wrong: %v", f.dk.Calls)
	}
	if !f.st.deleted {
		t.Fatal("the database row was not deleted")
	}
	a := f.auditFor("database.deleted")
	if a == nil || !strings.Contains(string(a.Metadata), `"final_backup":"taken"`) || !strings.Contains(string(a.Metadata), ff.id.String()) ||
		!strings.Contains(string(a.Metadata), `"bucket_objects":"kept"`) {
		t.Fatalf("audit: %+v", a)
	}
}

func TestFinalBackupFailureBlocksTheDelete(t *testing.T) {
	ff := &fakeFinal{applies: true, code: contracts.BackupErrEndpointUnreachable}
	f := finalFixture(t, ff)
	err := f.svc.HandleDelete(context.Background(), f.deleteJob(false))
	if err == nil || !queue.IsPermanent(err) {
		t.Fatalf("want a permanent failure, got %v", err)
	}
	if f.count("Stop")+f.count("Remove")+f.count("RemoveVolume") != 0 || f.st.deleted || len(f.rev.calls) != 0 {
		t.Fatalf("a blocked delete touched something: %v", f.dk.Calls)
	}
	r := f.st.snapshot()
	if r.Status != "ready" || !r.DeleteBlockedCode.Valid || r.DeleteBlockedCode.String != "endpoint_unreachable" {
		t.Fatalf("row: status=%s blocked=%+v", r.Status, r.DeleteBlockedCode)
	}
	if a := f.auditFor("database.delete_blocked"); a == nil || !strings.Contains(string(a.Metadata), "endpoint_unreachable") {
		t.Fatalf("audit: %+v", f.st.audits)
	}
	if f.auditFor("database.deleted") != nil {
		t.Fatal("a blocked delete was audited as deleted")
	}
}

func TestFinalBackupFailureWithContainerDownIsError(t *testing.T) {
	ff := &fakeFinal{applies: true, code: contracts.BackupErrDbUnavailable}
	f := finalFixture(t, ff)
	f.dk.Containers[f.row.ContainerName.String].Running = false
	if err := f.svc.HandleDelete(context.Background(), f.deleteJob(false)); err == nil || !queue.IsPermanent(err) {
		t.Fatalf("got %v", err)
	}
	if r := f.st.snapshot(); r.Status != "error" || r.DeleteBlockedCode.String != "db_unavailable" {
		t.Fatalf("row: %s %+v", r.Status, r.DeleteBlockedCode)
	}
}

func TestFinalBackupRetryableErrorAndShutdownDoNotBlock(t *testing.T) {
	ff := &fakeFinal{applies: true, err: errors.New("db hiccup")}
	f := finalFixture(t, ff)
	err := f.svc.HandleDelete(context.Background(), f.deleteJob(false))
	if err == nil || queue.IsPermanent(err) {
		t.Fatalf("want a retryable error, got %v", err)
	}
	if r := f.st.snapshot(); r.Status != "deleting" || r.DeleteBlockedCode.Valid {
		t.Fatalf("a retryable error changed the row: %s %+v", r.Status, r.DeleteBlockedCode)
	}

	// The agent stopping mid-backup is not a failed backup.
	ctx, cancel := context.WithCancel(context.Background())
	ff2 := &fakeFinal{applies: true, code: contracts.BackupErrInterrupted}
	f2 := finalFixture(t, ff2)
	cancel()
	if err := f2.svc.HandleDelete(ctx, f2.deleteJob(false)); err == nil || queue.IsPermanent(err) {
		t.Fatalf("shutdown: %v", err)
	}
	if r := f2.st.snapshot(); r.Status != "deleting" || r.DeleteBlockedCode.Valid {
		t.Fatalf("shutdown blocked the delete: %s", r.Status)
	}
}

func TestFinalBackupSkipDeletesWithoutBackup(t *testing.T) {
	ff := &fakeFinal{applies: true, code: "endpoint_unreachable"}
	f := finalFixture(t, ff)
	if err := f.svc.HandleDelete(context.Background(), f.deleteJob(true)); err != nil {
		t.Fatal(err)
	}
	if ff.taken != 0 || !f.st.deleted {
		t.Fatalf("taken=%d deleted=%v", ff.taken, f.st.deleted)
	}
	if a := f.auditFor("database.deleted"); a == nil || !strings.Contains(string(a.Metadata), `"final_backup":"skipped"`) {
		t.Fatalf("audit: %+v", a)
	}
}

// The skip choice is re-checked by the agent: a requester without backup.manage
// (here: demoted to a role that has database.delete but not backup.manage cannot
// exist, so the role is dropped altogether) is refused before anything happens.
func TestFinalBackupSkipNeedsTheRoleAtRunTime(t *testing.T) {
	ff := &fakeFinal{applies: true}
	f := finalFixture(t, ff)
	f.st.hasRole = false
	err := f.svc.HandleDelete(context.Background(), f.deleteJob(true))
	if err == nil || !queue.IsPermanent(err) || f.st.deleted || f.count("Stop") != 0 {
		t.Fatalf("got %v", err)
	}
}

func TestNoTargetDeletesAsBefore(t *testing.T) {
	ff := &fakeFinal{applies: false, code: "endpoint_unreachable"}
	f := finalFixture(t, ff)
	if err := f.svc.HandleDelete(context.Background(), f.deleteJob(false)); err != nil {
		t.Fatal(err)
	}
	if ff.taken != 0 || !f.st.deleted {
		t.Fatalf("taken=%d deleted=%v", ff.taken, f.st.deleted)
	}
	if a := f.auditFor("database.deleted"); a == nil || !strings.Contains(string(a.Metadata), `"final_backup":"none"`) {
		t.Fatalf("audit: %+v", a)
	}
	// A skip flag with no backup to skip is ignored, not an error.
	f2 := finalFixture(t, &fakeFinal{applies: false})
	if err := f2.svc.HandleDelete(context.Background(), f2.deleteJob(true)); err != nil || !f2.st.deleted {
		t.Fatalf("skip without a target: %v", err)
	}
}
