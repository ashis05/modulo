package crashwatch

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/ashis05/modulo/agent/internal/dockerx"
	"github.com/ashis05/modulo/agent/internal/obs"
	"github.com/ashis05/modulo/agent/internal/obs/redact"
)

// The facts are stored BEFORE anything is read for the lines. If loading the
// redactor kills the process (an OOM kill leaves no time for anything), the row
// is already there, so the start-up catch-up cannot record the crash again and
// loop.
func TestCrashFactsAreStoredBeforeTheRedactorIsLoaded(t *testing.T) {
	f := newFixture(t)
	f.docker.Obs.Restarts = map[string]dockerx.RestartInfo{f.cname: {Exists: true, ExitCode: 7}}
	f.docker.Obs.Logs = map[string][]dockerx.LogLine{f.cname: {{Text: "last words"}}}
	rowsAtLoad := -1
	f.w.LoadRedactor = func(context.Context, obs.Target) (*redact.Redactor, error) {
		rowsAtLoad = len(f.store.rows)
		return redact.New([]string{secret}), nil
	}
	f.die(f.cname, f.appLabels(), 7)
	if rowsAtLoad != 1 {
		t.Fatalf("the row was %d (not 1) when the redactor was loaded", rowsAtLoad)
	}
	if len(f.store.rows) != 1 || !f.store.rows[0].LastLines.Valid || f.store.rows[0].LastLines.String != "last words" {
		t.Fatalf("%+v", f.store.rows)
	}
}

func TestACrashWhileLoadingTheRedactorStillLeavesTheFacts(t *testing.T) {
	for name, load := range map[string]func(context.Context, obs.Target) (*redact.Redactor, error){
		"error": func(context.Context, obs.Target) (*redact.Redactor, error) { return nil, errors.New("too large") },
		"panic": func(context.Context, obs.Target) (*redact.Redactor, error) { panic("boom with " + secret) },
	} {
		f := newFixture(t)
		f.docker.Obs.Restarts = map[string]dockerx.RestartInfo{f.cname: {Exists: true, ExitCode: 9}}
		f.docker.Obs.Logs = map[string][]dockerx.LogLine{f.cname: {{Text: "x"}}}
		f.w.LoadRedactor = load
		f.die(f.cname, f.appLabels(), 9)
		if len(f.store.rows) != 1 || f.store.rows[0].ExitCode.Int32 != 9 || f.store.rows[0].LastLines.Valid {
			t.Fatalf("%s: facts without lines expected: %+v", name, f.store.rows)
		}
		if strings.Contains(f.logs.String(), secret) {
			t.Fatalf("%s: the panic text reached the log", name)
		}
		// The catch-up after a restart does not write it again.
		f.advance(time.Hour)
		f.docker.Obs.Restarts[f.cname] = dockerx.RestartInfo{Exists: true, ExitCode: 9, FinishedAt: f.now.Add(-time.Hour)}
		f.w.CatchUp(context.Background())
		n := 0
		for _, r := range f.store.rows {
			if r.ContainerName == f.cname {
				n++
			}
		}
		if n != 1 {
			t.Fatalf("%s: the app's crash was recorded %d times", name, n)
		}
	}
}

// The container's own old values are hidden in the crash lines too; a
// container that is gone gets facts only.
func TestCrashLinesHideTheContainersOwnValues(t *testing.T) {
	f := newFixture(t)
	f.docker.Obs.Restarts = map[string]dockerx.RestartInfo{f.cname: {Exists: true, ExitCode: 1}}
	f.docker.Obs.Logs = map[string][]dockerx.LogLine{f.cname: {{Text: "using old-container-pw-9f8e7d and port 3000"}}}
	f.docker.SetEnv(f.cname, dockerx.EnvVar{Key: "DB_PASSWORD", Value: "old-container-pw-9f8e7d"}, dockerx.EnvVar{Key: "PORT", Value: "3000"})
	f.die(f.cname, f.appLabels(), 1)
	got := f.store.rows[0].LastLines.String
	if strings.Contains(got, "old-container-pw") || !strings.Contains(got, "port 3000") {
		t.Fatalf("%q", got)
	}
}

func TestCrashLinesAreSkippedWhenTheContainersEnvCannotBeRead(t *testing.T) {
	for name, set := range map[string]func(f *fixture){
		"inspect fails": func(f *fixture) { f.docker.Obs.EnvErr = map[string]error{f.cname: errors.New("daemon down")} },
		"gone":          func(f *fixture) { f.docker.Obs.Env = nil }, // Logs set but marked gone below
	} {
		f := newFixture(t)
		f.docker.Obs.Restarts = map[string]dockerx.RestartInfo{f.cname: {Exists: true, ExitCode: 1}}
		f.docker.Obs.Logs = map[string][]dockerx.LogLine{f.cname: {{Text: "secret old-container-pw-9f8e7d"}}}
		set(f)
		if name == "gone" {
			delete(f.docker.Obs.Logs, f.cname) // the fake has no such container any more
			f.docker.Obs.Logs = map[string][]dockerx.LogLine{}
		}
		f.die(f.cname, f.appLabels(), 1)
		if len(f.store.rows) != 1 || f.store.rows[0].LastLines.Valid {
			t.Fatalf("%s: %+v", name, f.store.rows)
		}
	}
}
