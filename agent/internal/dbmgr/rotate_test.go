package dbmgr

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/ashis05/modulo/agent/internal/dockerx"
	"github.com/ashis05/modulo/agent/internal/queue"
	"github.com/ashis05/modulo/contracts"
	"github.com/google/uuid"
)

func readyFixture(t *testing.T, kind, version string) *fixture {
	t.Helper()
	f := newFixture(t, kind, version)
	if err := f.svc.HandleCreate(context.Background(), f.job(contracts.JobDatabaseCreate)); err != nil {
		t.Fatal(err)
	}
	f.st.role = "admin"
	f.rd.targets = []RedeployTarget{{AppID: uuid.New(), ProjectID: f.row.ProjectID, BuildID: uuid.New(), ImageRef: "reg/app:1"}}
	return f
}

func TestRotatePostgres(t *testing.T) {
	f := readyFixture(t, "postgres", "18")
	old := f.st.snapshot().SealedPassword
	oldPw := f.passwords()[0]
	nExec := len(f.dk.ExecCalls)
	if err := f.svc.HandleRotate(context.Background(), f.job(contracts.JobDatabaseRotate)); err != nil {
		t.Fatal(err)
	}
	row := f.st.snapshot()
	if bytes.Equal(old, row.SealedPassword) || row.Error.Valid || row.Status != "ready" {
		t.Fatalf("row after rotate: %+v", row)
	}
	newPw := f.passwords()[0]
	if newPw == oldPw {
		t.Fatal("the password did not change")
	}
	// ro and rw are untouched; only app changes.
	if len(f.dk.ExecCalls) != nExec+1 {
		t.Fatal("one exec expected")
	}
	e := f.dk.ExecCalls[nExec]
	if e.Stdin != RoleLockHoldersSQL()+"ALTER ROLE app PASSWORD '"+newPw+"';\n" {
		t.Fatalf("stdin %q", e.Stdin)
	}
	f.assertNoSecretInArgvOrEnv()
	if len(f.rd.queued) != 1 || f.rd.by[0] != f.user {
		t.Fatalf("redeploys %+v", f.rd.queued)
	}
	if last := f.st.audits[len(f.st.audits)-1]; last.Action != "database.password_rotated" || strings.Contains(string(last.Metadata), newPw) {
		t.Fatalf("audit %+v", last)
	}
}

func TestRotateApplyFailureLeavesMarkerAndConverges(t *testing.T) {
	f := readyFixture(t, "postgres", "17")
	ctx := context.Background()
	f.dk.ExecFunc = func(dockerx.FakeExec) (int, string, error) { return 1, "ERROR:  57P01", nil }
	if err := f.svc.HandleRotate(ctx, f.job(contracts.JobDatabaseRotate)); err == nil {
		t.Fatal("expected an error")
	}
	row := f.st.snapshot()
	if !RotationPending(row) || row.Status != "ready" {
		t.Fatalf("the panel needs the marker on a ready row: %+v", row)
	}
	if len(f.rd.queued) != 0 {
		t.Fatal("redeployed before the password was applied")
	}
	pending := row.SealedPassword
	// The retry applies the SAME sealed password; it does not rotate again.
	f.dk.ExecFunc = func(dockerx.FakeExec) (int, string, error) { return 0, "", nil }
	if err := f.svc.HandleRotate(ctx, f.job(contracts.JobDatabaseRotate)); err != nil {
		t.Fatal(err)
	}
	row = f.st.snapshot()
	if !bytes.Equal(pending, row.SealedPassword) || row.Error.Valid {
		t.Fatalf("retry did not converge on the sealed password: %+v", row.Error)
	}
	if len(f.rd.queued) != 1 {
		t.Fatalf("%d redeploys", len(f.rd.queued))
	}
	// Reconcile's repair entry point is idempotent.
	if err := f.svc.ApplyAppPassword(ctx, row); err != nil {
		t.Fatal(err)
	}
}

func TestRotateCrashAfterApplyDoesNotRedeployTwice(t *testing.T) {
	f := readyFixture(t, "postgres", "18")
	f.st.failOn["ClearDatabaseRotationMarker"] = nil // (no such failure hook: crash simulated below)
	ctx := context.Background()
	// Run to the end, then put the marker back as if the last write was lost.
	if err := f.svc.HandleRotate(ctx, f.job(contracts.JobDatabaseRotate)); err != nil {
		t.Fatal(err)
	}
	f.st.row.Error.String, f.st.row.Error.Valid = RotationMarker, true
	if err := f.svc.HandleRotate(ctx, f.job(contracts.JobDatabaseRotate)); err != nil {
		t.Fatal(err)
	}
	if len(f.rd.queued) != 1 {
		t.Fatalf("%d redeploys, want 1", len(f.rd.queued))
	}
}

func TestRotateRefusals(t *testing.T) {
	f := readyFixture(t, "postgres", "18")
	ctx := context.Background()
	f.st.role = "developer"
	if err := f.svc.HandleRotate(ctx, f.job(contracts.JobDatabaseRotate)); err == nil || !queue.IsPermanent(err) {
		t.Fatalf("developer: %v", err)
	}
	f.st.role = "admin"
	for _, status := range []string{"creating", "error", "restarting", "deleting"} {
		f.st.row.Status = status
		before := f.st.snapshot().SealedPassword
		if err := f.svc.HandleRotate(ctx, f.job(contracts.JobDatabaseRotate)); err == nil || !queue.IsPermanent(err) {
			t.Fatalf("%s: %v", status, err)
		}
		if !bytes.Equal(before, f.st.snapshot().SealedPassword) {
			t.Fatalf("%s: the password changed", status)
		}
	}
	if err := f.svc.HandleRotate(ctx, f.systemJob(contracts.JobDatabaseRotate)); err == nil {
		t.Fatal("a system rotate was accepted")
	}
}

func TestRotateRedis(t *testing.T) {
	f := readyFixture(t, "redis", "8")
	creates := f.count("CreateAndStart")
	if err := f.svc.HandleRotate(context.Background(), f.job(contracts.JobDatabaseRotate)); err != nil {
		t.Fatal(err)
	}
	newPw := f.passwords()[0]
	hash := sha256Hex(newPw)
	var wrote, setuser bool
	for _, e := range f.dk.ExecCalls {
		if strings.Join(e.Cmd, " ") == "sh -c cat > "+AppHashFile+".tmp && mv "+AppHashFile+".tmp "+AppHashFile && e.Stdin == hash {
			wrote = true
		}
		if e.Stdin == "ACL SETUSER app resetpass #"+hash+"\n" {
			setuser = true
			if strings.Contains(strings.Join(e.Cmd, " "), newPw) {
				t.Fatal("password in argv")
			}
		}
	}
	if !wrote || !setuser {
		t.Fatalf("hash file written %v, SETUSER %v", wrote, setuser)
	}
	// No recreate: open connections survive, and the hash file keeps it across restarts.
	if f.count("CreateAndStart") != creates || f.count("RemoveKeepVolumes") != 1 {
		t.Fatal("the container was recreated for a rotation")
	}
	f.assertNoSecretInArgvOrEnv()
	creates = f.count("CreateAndStart")
	if err := f.svc.ApplyAppPassword(context.Background(), f.st.snapshot()); err != nil {
		t.Fatal(err)
	}
	if f.count("CreateAndStart") != creates {
		t.Fatal("apply recreated a running container")
	}
}

// If the container is gone when the apply runs, it is recreated from the row
// (new hash baked in) on the same volume and the apply finishes.
func TestRotateRedisWithMissingContainerConverges(t *testing.T) {
	f := readyFixture(t, "redis", "7")
	ctx := context.Background()
	f.dk.Fail = map[string]error{"Exec": errors.New("boom")}
	if err := f.svc.HandleRotate(ctx, f.job(contracts.JobDatabaseRotate)); err == nil {
		t.Fatal("expected error")
	}
	if !RotationPending(f.st.snapshot()) {
		t.Fatal("marker missing")
	}
	f.dk.Fail = nil
	delete(f.dk.Containers, f.row.ContainerName.String) // lost meanwhile
	if err := f.svc.HandleRotate(ctx, f.job(contracts.JobDatabaseRotate)); err != nil {
		t.Fatal(err)
	}
	c := f.dk.Containers[f.row.ContainerName.String]
	if c == nil || !strings.Contains(c.Spec.Env[0], "#"+sha256Hex(f.passwords()[0])) || f.st.snapshot().Error.Valid {
		t.Fatal("did not converge")
	}
	if _, ok := f.dk.Volumes[f.row.VolumeName.String]; !ok || len(f.dk.VolumesRemovedByRemove) != 0 {
		t.Fatal("volume lost")
	}
}

// pendRotation leaves the row as HandleRotate's first step does: a new sealed
// app password and the marker, nothing applied.
func pendRotation(f *fixture) string {
	newSealed, _, _ := f.seals.SealOwn([]byte("pending-password-0123456789abcdef"))
	f.st.mu.Lock()
	f.st.row.SealedPassword = newSealed
	f.st.row.Error.String, f.st.row.Error.Valid = RotationMarker, true
	f.st.mu.Unlock()
	return "pending-password-0123456789abcdef"
}

func TestAStatusChangeNeverForgetsAPendingRotation(t *testing.T) {
	f := readyFixture(t, "postgres", "18")
	pendRotation(f)
	for _, to := range []contracts.DatabaseStatus{contracts.DatabaseRestarting, contracts.DatabaseError, contracts.DatabaseReady} {
		if _, err := f.svc.transition(context.Background(), f.row.ID, str(contracts.DatabaseReady, contracts.DatabaseRestarting, contracts.DatabaseError), to, "some failure text"); err != nil {
			t.Fatal(err)
		}
		if !RotationPending(f.st.snapshot()) {
			t.Fatalf("the marker was lost moving to %s", to)
		}
	}
}

func TestRestartFinishesAPendingRotation(t *testing.T) {
	f := readyFixture(t, "postgres", "18")
	pw := pendRotation(f)
	nExec := len(f.dk.ExecCalls)
	if err := f.svc.HandleRestart(context.Background(), f.job(contracts.JobDatabaseRestart)); err != nil {
		t.Fatal(err)
	}
	row := f.st.snapshot()
	if row.Status != "ready" || row.Error.Valid {
		t.Fatalf("row %s / %q", row.Status, row.Error.String)
	}
	applied := false
	for _, e := range f.dk.ExecCalls[nExec:] {
		applied = applied || e.Stdin == RoleLockHoldersSQL()+"ALTER ROLE app PASSWORD '"+pw+"';\n"
	}
	if !applied {
		t.Fatal("restart did not apply the pending password")
	}
	if len(f.rd.queued) != 1 {
		t.Fatalf("redeploys %d", len(f.rd.queued))
	}
	f.assertNoSecretInArgvOrEnv()
}

func TestRestartKeepsTheMarkerWhenTheApplyFails(t *testing.T) {
	f := readyFixture(t, "postgres", "18")
	pendRotation(f)
	f.dk.ExecFunc = func(call dockerx.FakeExec) (int, string, error) {
		if strings.Contains(call.Stdin, "ALTER ROLE") {
			return 1, "ERROR:  XX000", nil
		}
		return 0, "", nil
	}
	if err := f.svc.HandleRestart(context.Background(), f.job(contracts.JobDatabaseRestart)); err == nil {
		t.Fatal("want an error so the job retries")
	}
	row := f.st.snapshot()
	if !RotationPending(row) || row.Status != "ready" {
		t.Fatalf("row %s / %q", row.Status, row.Error.String)
	}
	if len(f.rd.queued) != 0 {
		t.Fatal("redeployed apps with a password the database rejects")
	}
}

func TestRedisAppHashWrittenAtomically(t *testing.T) {
	f := readyFixture(t, "redis", "7")
	f.dk.ExecCalls = nil
	if err := f.svc.HandleRotate(context.Background(), f.job(contracts.JobDatabaseRotate)); err != nil {
		t.Fatal(err)
	}
	for _, e := range f.dk.ExecCalls {
		j := strings.Join(e.Cmd, " ")
		if strings.Contains(j, AppHashFile) {
			if !strings.Contains(j, AppHashFile+".tmp") || !strings.Contains(j, "mv ") || strings.Contains(j, "cat > "+AppHashFile+" ") {
				t.Fatalf("the hash file is written in place: %s", j)
			}
			return
		}
	}
	t.Fatal("no hash file write seen")
}

func TestRedisStartCommandIgnoresAPartialHashFile(t *testing.T) {
	f := readyFixture(t, "redis", "7")
	for _, s := range f.dk.Specs {
		if len(s.Cmd) == 3 && strings.Contains(s.Cmd[2], AppHashFile) {
			if !strings.Contains(s.Cmd[2], "grep -qxE") {
				t.Fatalf("the start command trusts any non-empty hash file: %s", s.Cmd[2])
			}
			return
		}
	}
	t.Fatal("no redis spec")
}
