package dbmgr

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"testing"

	"github.com/ashis05/modulo/agent/internal/dockerx"
	"github.com/ashis05/modulo/contracts"
	"github.com/jackc/pgx/v5/pgtype"
)

const mib = int64(1) << 20

func newUsageFixture(t *testing.T, kind, version string) (*reconFixture, *usageLoop) {
	t.Helper()
	rf := newReconFixture(t, kind, version)
	u := &usageLoop{
		store: rf.ms, docker: rf.dk, sealer: rf.seals, locker: &fakeLocker{},
		log: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	return rf, u
}

// setSize makes the Fake report this many MiB for the database's volume.
func (rf *reconFixture) setSize(mb int64) {
	if rf.dk.VolumeBytes == nil {
		rf.dk.VolumeBytes = map[string]int64{}
	}
	rf.dk.VolumeBytes[rf.row.VolumeName.String] = mb * mib
}

func (rf *reconFixture) guardCalls() (on, off int) {
	for _, e := range rf.dk.ExecCalls {
		switch {
		case strings.Contains(e.Stdin, "ALTER SYSTEM SET default_transaction_read_only = on"):
			on++
		case strings.Contains(e.Stdin, "ALTER SYSTEM RESET default_transaction_read_only"):
			off++
		}
	}
	return
}

func countAction(rf *reconFixture, a string) int {
	n := 0
	for _, x := range rf.ms.auditActions() {
		if x == a {
			n++
		}
	}
	return n
}

func TestUsageRecordsSizeAndHealth(t *testing.T) {
	rf, u := newUsageFixture(t, "postgres", "17")
	rf.setSize(100) // quota 2048
	if err := u.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	got := rf.ms.row(rf.id())
	if got.VolumeBytes.Int64 != 100*mib || got.OverQuota || got.ReadOnlyGuard || got.Health.String != "healthy" {
		t.Fatalf("row %+v", got)
	}
	if len(rf.ms.auditActions()) != 0 {
		t.Fatalf("audits %v", rf.ms.auditActions())
	}
	on, off := rf.guardCalls()
	if on+off != 0 {
		t.Fatal("guard touched below the thresholds")
	}
}

func TestUsageHealthMapping(t *testing.T) {
	rf, u := newUsageFixture(t, "postgres", "17")
	name := rf.row.ContainerName.String
	cases := []struct {
		setup func()
		want  string
	}{
		{func() { rf.dk.Health = map[string]string{name: "unhealthy"} }, "unhealthy"},
		{func() { rf.dk.Health = map[string]string{name: "starting"} }, "starting"},
		{func() { rf.dk.Health = nil; rf.dk.Containers[name].Running = false }, "stopped"},
		{func() { delete(rf.dk.Containers, name) }, "missing"},
	}
	for _, c := range cases {
		c.setup()
		if err := u.Run(context.Background()); err != nil {
			t.Fatal(err)
		}
		if got := rf.ms.row(rf.id()).Health.String; got != c.want {
			t.Fatalf("health %q, want %q", got, c.want)
		}
	}
}

func TestUsageWarningOncePerCrossing(t *testing.T) {
	rf, u := newUsageFixture(t, "postgres", "17") // quota 2048 MiB
	ctx := context.Background()
	for _, mb := range []int64{1600, 1700, 1800} { // 1638.4 is 80%
		rf.setSize(mb)
		if err := u.Run(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if n := countAction(rf, AuditQuotaWarning); n != 1 {
		t.Fatalf("warning rows %d, want 1", n)
	}
	rf.setSize(1000) // back under
	_ = u.Run(ctx)
	rf.setSize(1700) // crossing again
	_ = u.Run(ctx)
	if n := countAction(rf, AuditQuotaWarning); n != 2 {
		t.Fatalf("warning rows %d after a second crossing, want 2", n)
	}
	if rf.ms.row(rf.id()).OverQuota {
		t.Fatal("over quota at 83%")
	}
}

func TestUsageOverQuotaFlagSetsAndClears(t *testing.T) {
	rf, u := newUsageFixture(t, "postgres", "17")
	ctx := context.Background()
	rf.setSize(2100) // 102%
	_ = u.Run(ctx)
	got := rf.ms.row(rf.id())
	if !got.OverQuota || got.ReadOnlyGuard {
		t.Fatalf("at 102%%: over=%v guard=%v", got.OverQuota, got.ReadOnlyGuard)
	}
	if on, _ := rf.guardCalls(); on != 0 {
		t.Fatal("guard on below 120%")
	}
	if countAction(rf, AuditQuotaOver) != 1 {
		t.Fatalf("audits %v", rf.ms.auditActions())
	}
	_ = u.Run(ctx) // still over: no second row
	if countAction(rf, AuditQuotaOver) != 1 {
		t.Fatal("over-quota audited twice")
	}
	rf.setSize(1000)
	_ = u.Run(ctx)
	if rf.ms.row(rf.id()).OverQuota {
		t.Fatal("over quota did not clear")
	}
}

func TestUsageGuardOnAt120AndHysteresis(t *testing.T) {
	rf, u := newUsageFixture(t, "postgres", "17")
	ctx := context.Background()
	rf.setSize(2500) // 122%
	if err := u.Run(ctx); err != nil {
		t.Fatal(err)
	}
	got := rf.ms.row(rf.id())
	if !got.ReadOnlyGuard || !got.OverQuota {
		t.Fatalf("guard=%v over=%v", got.ReadOnlyGuard, got.OverQuota)
	}
	on, off := rf.guardCalls()
	if on != 1 || off != 0 {
		t.Fatalf("on=%d off=%d", on, off)
	}
	for _, e := range rf.dk.ExecCalls {
		if strings.Contains(e.Stdin, "read_only") && (len(e.Cmd) == 0 || e.Cmd[0] != "psql") {
			t.Fatalf("guard run with %v", e.Cmd)
		}
	}
	if !strings.Contains(rf.dk.ExecCalls[len(rf.dk.ExecCalls)-1].Stdin, "pg_reload_conf()") {
		t.Fatal("no reload")
	}
	// Between 100% and 120% the guard stays on, and is not re-applied.
	rf.setSize(2200)
	_ = u.Run(ctx)
	if got := rf.ms.row(rf.id()); !got.ReadOnlyGuard || !got.OverQuota {
		t.Fatal("guard dropped inside the hysteresis band")
	}
	if on2, _ := rf.guardCalls(); on2 != 1 {
		t.Fatalf("guard applied %d times", on2)
	}
	// Below 100% it clears.
	rf.setSize(1500)
	_ = u.Run(ctx)
	got = rf.ms.row(rf.id())
	if got.ReadOnlyGuard || got.OverQuota {
		t.Fatalf("guard=%v over=%v after dropping below 100%%", got.ReadOnlyGuard, got.OverQuota)
	}
	if _, off := rf.guardCalls(); off != 1 {
		t.Fatalf("off=%d", off)
	}
	if countAction(rf, AuditReadOnlyGuardOn) != 1 || countAction(rf, AuditReadOnlyGuardOff) != 1 {
		t.Fatalf("audits %v", rf.ms.auditActions())
	}
}

func TestUsageGuardClearsWhenTheQuotaIsRaised(t *testing.T) {
	rf, u := newUsageFixture(t, "postgres", "17")
	ctx := context.Background()
	rf.setSize(2500)
	_ = u.Run(ctx)
	if !rf.ms.row(rf.id()).ReadOnlyGuard {
		t.Fatal("guard not on")
	}
	rf.ms.rows[rf.id()].DiskQuotaMb = 4096 // an owner raised it; 2500 MiB is 61%
	_ = u.Run(ctx)
	if got := rf.ms.row(rf.id()); got.ReadOnlyGuard || got.OverQuota {
		t.Fatal("guard stayed on after the quota was raised")
	}
}

func TestUsageGuardFailureIsRetried(t *testing.T) {
	rf, u := newUsageFixture(t, "postgres", "17")
	ctx := context.Background()
	rf.setSize(2500)
	fail := true
	rf.dk.ExecFunc = func(dockerx.FakeExec) (int, string, error) {
		if fail {
			return 0, "", errors.New("docker down")
		}
		return 0, "", nil
	}
	_ = u.Run(ctx)
	if got := rf.ms.row(rf.id()); got.ReadOnlyGuard || !got.OverQuota {
		t.Fatalf("a failed exec must not set the flag: guard=%v over=%v", got.ReadOnlyGuard, got.OverQuota)
	}
	fail = false
	_ = u.Run(ctx)
	if !rf.ms.row(rf.id()).ReadOnlyGuard {
		t.Fatal("not retried")
	}
}

func TestUsageNoGuardForRedisAndNoExec(t *testing.T) {
	rf, u := newUsageFixture(t, "redis", "7") // quota 512 MiB
	rf.setSize(900)
	rf.dk.ExecCalls = nil
	_ = u.Run(context.Background())
	got := rf.ms.row(rf.id())
	if got.ReadOnlyGuard || !got.OverQuota {
		t.Fatalf("guard=%v over=%v", got.ReadOnlyGuard, got.OverQuota)
	}
	if len(rf.dk.ExecCalls) != 0 {
		t.Fatal("redis got an exec")
	}
}

func TestUsageSkipsAMissingVolumeAndOtherStatuses(t *testing.T) {
	rf, u := newUsageFixture(t, "postgres", "17")
	delete(rf.dk.VolumeBytes, rf.row.VolumeName.String)
	delete(rf.dk.Volumes, rf.row.VolumeName.String)
	_ = u.Run(context.Background())
	if len(rf.ms.usage) != 0 {
		t.Fatal("usage stored for a missing volume")
	}
	rf.ms.rows[rf.id()].Status = "deleting"
	rf.dk.Volumes[rf.row.VolumeName.String] = dockerx.FakeVolume{Labels: map[string]string{contracts.LabelDatabase: rf.id().String()}}
	rf.setSize(5000)
	rf.ms.rows[rf.id()].Health = pgtype.Text{}
	_ = u.Run(context.Background())
	if len(rf.ms.usage) != 0 || rf.ms.row(rf.id()).Health.Valid {
		t.Fatal("a deleting database was measured")
	}
}

func TestGuardSQLIsFixedText(t *testing.T) {
	for _, on := range []bool{true, false} {
		s := GuardSQL(on)
		if strings.Contains(s, "'") || !strings.Contains(s, "pg_reload_conf") {
			t.Fatalf("%q", s)
		}
	}
}
