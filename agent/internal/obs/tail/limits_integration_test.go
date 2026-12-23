//go:build integration

package tail

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/ashis05/modulo/agent/internal/dockerx"
	"github.com/ashis05/modulo/contracts"
)

// An app that prints as fast as it can, with Live open. Excess RAW lines are
// dropped before redaction and counted; a batch goes out at most every MinGap.
func TestNoisyAppIsRateLimitedAndCountedAsSkipped(t *testing.T) {
	e := newEnv(t, "viewer", func(o *Options) {
		o.MinGap = 100 * time.Millisecond
		o.Flush = 50 * time.Millisecond
		o.RateLines, o.RateBurst = 100, 100
	})
	r := e.start(opts{})
	stop := e.keepSeen(r)
	defer stop()
	e.waitFor("the follow", func() bool { return e.following(e.cname, 1) })
	const emitted = 3000
	begun := time.Now()
	for i := 0; i < emitted; i += 100 {
		for j := 0; j < 100; j++ {
			e.fake.EmitLog(e.cname, dockerx.LogLine{TS: e.base.Add(time.Duration(i+j) * time.Microsecond), Stream: "stdout", Text: fmt.Sprintf("noise %d", i+j)})
		}
		time.Sleep(10 * time.Millisecond)
	}
	elapsed := time.Since(begun)
	e.waitFor("some lines", func() bool { return len(e.texts(r)) > 0 })
	time.Sleep(300 * time.Millisecond)
	cancelAndWait(t, e, r)
	bs := e.batches(r)
	lines, skipped := 0, 0
	for _, b := range bs {
		lines += len(b.Lines)
		skipped += b.Skipped
	}
	// 100 lines of burst plus 100 a second, plus the first screen (100 lines, not charged to the gate).
	maxLines := 200 + int(100*(elapsed+400*time.Millisecond).Seconds()) + 50
	if lines > maxLines {
		t.Errorf("%d lines went through in %s, at most %d expected", lines, elapsed, maxLines)
	}
	if lines+skipped < emitted-100 || lines+skipped > emitted+100 {
		t.Errorf("lines %d + skipped %d does not add up to %d emitted", lines, skipped, emitted)
	}
	if skipped < emitted/2 {
		t.Errorf("only %d lines were counted as skipped", skipped)
	}
	// About 10 batches a second at a 100 ms gap, never one per 50 lines.
	if limit := int((elapsed+800*time.Millisecond)/(100*time.Millisecond)) + 3; len(bs) > limit {
		t.Errorf("%d batches in %s (limit %d)", len(bs), elapsed, limit)
	}
	var marked bool
	for _, b := range bs {
		for _, m := range b.Marks {
			if m.Kind == "skipped" && m.Count > 0 && strings.HasPrefix(m.Text, "skipped ") {
				marked = true
			}
		}
	}
	if !marked {
		t.Error("no \"skipped N\" mark")
	}
}

func cancelAndWait(t *testing.T, e *env, r request) {
	t.Helper()
	if _, err := e.pool.Exec(context.Background(), `UPDATE obs_requests SET cancel_requested = true WHERE id = $1`, r.id); err != nil {
		t.Fatal(err)
	}
	e.waitFor("the end", func() bool { return e.ended(r) })
}

// After an env edit without a redeploy the container still runs with the old
// values; the tail hides them, but not PORT.
func TestTailHidesTheContainersOwnOldEnvValues(t *testing.T) {
	e := newEnv(t, "viewer", nil)
	e.fake.SetEnv(e.cname,
		dockerx.EnvVar{Key: "DB_PASSWORD", Value: "old-container-pw-9f8e7d"},
		dockerx.EnvVar{Key: "PORT", Value: "3000"}, dockerx.EnvVar{Key: "HOSTNAME", Value: "0.0.0.0"})
	r := e.start(opts{})
	defer e.keepSeen(r)()
	e.waitFor("the follow", func() bool { return e.following(e.cname, 1) })
	e.emit(e.cname, "login with old-container-pw-9f8e7d on port 3000 host 0.0.0.0")
	e.waitFor("the line", func() bool { return len(e.texts(r)) > 0 })
	got := e.texts(r)[0]
	if strings.Contains(got, "old-container-pw") || !strings.Contains(got, "port 3000 host 0.0.0.0") {
		t.Fatalf("%q", got)
	}
}

func TestTailEndsRedactionFailedWhenTheContainerCannotBeInspected(t *testing.T) {
	e := newEnv(t, "viewer", nil)
	e.fake.Obs.EnvErr = map[string]error{e.cname: errors.New("daemon says old-container-pw-9f8e7d")}
	r := e.start(opts{})
	e.waitFor("the end", func() bool { return e.ended(r) })
	row := e.row(r)
	if row.Status != "failed" || row.ErrorCode.String != contracts.ObsErrRedactionFailed {
		t.Fatalf("%q %q", row.Status, row.ErrorCode.String)
	}
	if e.following(e.cname, 1) {
		t.Fatal("the container was followed without its values")
	}
	if strings.Contains(e.logs.String(), "old-container-pw") {
		t.Fatal("a value reached the agent log")
	}
}

// A panic ends THAT tail with "internal"; the log has the type, never the text.
type panicEnv struct{ *dockerx.Fake }

func (panicEnv) InspectEnv(context.Context, string) (dockerx.ContainerEnv, error) {
	panic("PANIC-TEXT-WITH-A-LOG-LINE-4711")
}

func TestAPanicInATailEndsOnlyThatTailWithInternal(t *testing.T) {
	e := newEnv(t, "viewer", nil)
	e.m.Docker = panicEnv{e.fake}
	r := e.start(opts{})
	e.waitFor("the end", func() bool { return e.ended(r) })
	row := e.row(r)
	if row.Status != "failed" || row.ErrorCode.String != contracts.ObsErrInternal {
		t.Fatalf("%q %q", row.Status, row.ErrorCode.String)
	}
	if strings.Contains(e.logs.String(), "PANIC-TEXT") || !strings.Contains(e.logs.String(), "obs tail panicked") {
		t.Fatalf("log: %s", e.logs.String())
	}
	// The manager is fine: another tail starts and runs.
	e.m.Docker = e.fake
	r2 := e.start(opts{})
	defer e.keepSeen(r2)()
	e.waitFor("the follow", func() bool { return e.following(e.cname, 1) })
}
