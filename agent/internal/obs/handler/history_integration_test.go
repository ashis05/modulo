//go:build integration

package handler

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/ashis05/modulo/agent/internal/dockerx"
	"github.com/ashis05/modulo/contracts"
)

// current makes the deployment the app's current one (the target's container).
func (e *env) current() {
	e.t.Helper()
	if _, err := e.pool.Exec(context.Background(), `UPDATE apps SET current_deployment_id = $1 WHERE id = $2`, e.dep, e.app); err != nil {
		e.t.Fatal(err)
	}
}

// History also hides the values the target's CURRENT container was started
// with (an env edit without a redeploy leaves the old ones running).
func TestHistoryHidesTheCurrentContainersOwnValues(t *testing.T) {
	e := newEnv(t, "viewer")
	e.current()
	f := &dockerx.Fake{}
	f.SetEnv(e.cname, dockerx.EnvVar{Key: "API_KEY", Value: "old-running-key-4711x"}, dockerx.EnvVar{Key: "PORT", Value: "3000"})
	e.h.Env = f
	e.lines("boot with old-running-key-4711x on port 3000", "plain")
	r := e.submit(contracts.ObsKindLogs, contracts.ObsRequestInput{Range: "1h"}, opts{})
	e.run(r)
	res := e.logsResult(r)
	if len(res.Lines) != 2 {
		t.Fatalf("%d lines", len(res.Lines))
	}
	for _, l := range res.Lines {
		if strings.Contains(l.Text, "old-running") {
			t.Fatalf("an old value of the running container showed: %q", l.Text)
		}
	}
	if !strings.Contains(res.Lines[1].Text, "on port 3000") {
		t.Fatalf("PORT must not be hidden: %q", res.Lines[1].Text)
	}
}

func TestHistoryGoesOnWhenTheContainerIsGoneButFailsOnOtherInspectErrors(t *testing.T) {
	e := newEnv(t, "viewer")
	e.current()
	e.lines("hello " + appSecret)
	// No such container: the database values are used.
	e.h.Env = &dockerx.Fake{}
	r := e.submit(contracts.ObsKindLogs, contracts.ObsRequestInput{Range: "1h"}, opts{})
	e.run(r)
	if row := e.row(r); row.Status != "done" {
		t.Fatalf("status %q code %q", row.Status, row.ErrorCode.String)
	}
	if res := e.logsResult(r); len(res.Lines) != 1 || strings.Contains(res.Lines[0].Text, appSecret) {
		t.Fatalf("%+v", res.Lines)
	}
	// Any other failure: redaction_failed, and Loki is not asked.
	f := &dockerx.Fake{}
	f.Obs.EnvErr = map[string]error{e.cname: errors.New("daemon down")}
	e.h.Env = f
	calls := len(e.loki.Calls)
	r = e.submit(contracts.ObsKindLogs, contracts.ObsRequestInput{Range: "1h"}, opts{})
	e.run(r)
	row := e.row(r)
	if row.Status != "failed" || row.ErrorCode.String != contracts.ObsErrRedactionFailed {
		t.Fatalf("status %q code %q", row.Status, row.ErrorCode.String)
	}
	if len(e.loki.Calls) != calls {
		t.Fatal("Loki was asked although the redaction values could not be completed")
	}
}

// Through the real handler, a burst of history requests is held to two at a
// time; the rest wait a moment or are told busy.
func TestABurstOfHistoryRequestsIsHeldToTwoAtATime(t *testing.T) {
	e := newEnv(t, "viewer")
	e.lines("a", "b")
	e.h.logsLim = newLimiter(maxConcurrent, maxWaiters, 100*1e6) // 100 ms
	e.loki.Latency = 300 * 1e6                                   // 300 ms in Loki: the slots stay taken
	var reqs []request
	for i := 0; i < 8; i++ {
		reqs = append(reqs, e.submit(contracts.ObsKindLogs, contracts.ObsRequestInput{Range: "1h"}, opts{}))
	}
	var wg sync.WaitGroup
	for _, r := range reqs {
		wg.Add(1)
		go func() { defer wg.Done(); e.run(r) }()
	}
	wg.Wait()
	done, busy := 0, 0
	for _, r := range reqs {
		switch row := e.row(r); {
		case row.Status == "done":
			done++
		case row.Status == "refused" && row.ErrorCode.String == contracts.ObsErrBusy:
			busy++
		default:
			t.Fatalf("status %q code %q", row.Status, row.ErrorCode.String)
		}
	}
	if done < 2 || busy < 2 || done+busy != 8 {
		t.Fatalf("done %d busy %d", done, busy)
	}
}
