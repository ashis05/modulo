package crashwatch

import (
	"testing"
	"time"

	"github.com/ashis05/modulo/agent/internal/dockerx"
)

// An exit 137 that Docker only later says was an OOM kill (State.OOMKilled
// arrives after the die) is an oom row, not a plain exit; a 137 that stays
// unexplained after the grace is an exit.
func TestAnOOMStateThatArrivesAfterTheDieStillMakesAnOOMRow(t *testing.T) {
	f := newFixture(t)
	f.docker.Obs.Restarts = map[string]dockerx.RestartInfo{f.cname: {Exists: true, ExitCode: 137}}
	sleeps := 0
	f.w.Sleep = func(time.Duration) {
		sleeps++
		if sleeps == 3 { // Docker settles its state 300 ms after the die
			f.docker.Obs.Restarts[f.cname] = dockerx.RestartInfo{Exists: true, ExitCode: 137, OOMKilled: true}
		}
	}
	f.die(f.cname, f.appLabels(), 137)
	if len(f.store.rows) != 1 || f.store.rows[0].Kind != "oom" || !f.store.rows[0].OomKilled {
		t.Fatalf("%+v", f.store.rows)
	}
	if sleeps != 3 {
		t.Fatalf("waited %d steps, the grace should end when the state arrives", sleeps)
	}
}

func TestAnUnexplained137IsAnExitAfterTheGraceAndOtherCodesNeverWait(t *testing.T) {
	f := newFixture(t)
	f.docker.Obs.Restarts = map[string]dockerx.RestartInfo{f.cname: {Exists: true, ExitCode: 137}}
	sleeps := 0
	f.w.Sleep = func(time.Duration) { sleeps++ }
	f.die(f.cname, f.appLabels(), 137)
	if len(f.store.rows) != 1 || f.store.rows[0].Kind != "exit" || f.store.rows[0].OomKilled {
		t.Fatalf("%+v", f.store.rows)
	}
	if sleeps != 10 {
		t.Fatalf("the grace is 1 s in 100 ms steps, got %d", sleeps)
	}
	g := newFixture(t)
	n := 0
	g.w.Sleep = func(time.Duration) { n++ }
	g.docker.Obs.Restarts = map[string]dockerx.RestartInfo{g.cname: {Exists: true, ExitCode: 1}}
	g.die(g.cname, g.appLabels(), 1)
	if n != 0 {
		t.Fatalf("an exit 1 waited %d steps", n)
	}
}

// The grace is bounded by time, inspects included: when each step costs 600 ms
// (a slow daemon) the loop stops at twice the grace, not after ten steps.
func TestTheOOMGraceIsBoundedByTimeNotSteps(t *testing.T) {
	f := newFixture(t)
	f.docker.Obs.Restarts = map[string]dockerx.RestartInfo{f.cname: {Exists: true, ExitCode: 137}}
	sleeps := 0
	f.w.Sleep = func(time.Duration) {
		sleeps++
		f.mu.Lock()
		f.now = f.now.Add(600 * time.Millisecond)
		f.mu.Unlock()
	}
	f.die(f.cname, f.appLabels(), 137)
	if len(f.store.rows) != 1 || f.store.rows[0].Kind != "exit" {
		t.Fatalf("%+v", f.store.rows)
	}
	if sleeps != 4 { // 600, 1200, 1800 are under 2 s; the 4th step ends it at 2400 ms
		t.Fatalf("took %d steps, want 4", sleeps)
	}
}
