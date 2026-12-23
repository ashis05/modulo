// Package crashwatch records app and database crashes from Docker events:
// exit code, out-of-memory, restarts and the last lines the
// container printed (redacted, 4 KB at most). Nothing else records a crash after
// go-live, and Docker forgets it when a container is replaced.
//
// The rules, in order:
//
//   - a `die` shortly after a `kill` of the same container is a deliberate stop
//     (docker stop and kill, a deploy retiring the old container, a database
//     restart or delete) and is ignored. A crash emits no kill;
//   - the container is mapped to a row by the DATABASE: an app container's
//     modulo.deployment must be a deployment of the app whose modulo.app and
//     modulo.project labels match and the deployment must be live; a database
//     container's name must be a databases row's. Anything else (a probe, a
//     helper, a forged label) is ignored;
//   - per container, work is bounded: at most one inspect and log read every
//     MinGap, and five dies within five minutes make ONE restart_loop row and
//     silence until the loop ends, so a crash loop cannot flood the database or
//     Docker. Every callback is guarded: the watcher never panics or blocks the
//     agent;
//   - at start, after every resubscribe and hourly, a catch-up compares what
//     Docker says with what is recorded and writes a `missed` or `exit` row for
//     what happened while the agent was not watching. It records a stopped or
//     missing container ONCE (it looks for the row it would write).
//
// No audit_log row is written (crashes are system facts).
package crashwatch

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/agent/internal/deps"
	"github.com/ashis05/modulo/agent/internal/dockerx"
	"github.com/ashis05/modulo/agent/internal/obs"
	"github.com/ashis05/modulo/agent/internal/obs/rawredact"
	"github.com/ashis05/modulo/agent/internal/obs/redact"
	"github.com/ashis05/modulo/agent/internal/obs/redactload"
	"github.com/ashis05/modulo/contracts"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
)

// Store is the part of *db.Queries the watcher uses (a test can fake it).
type Store interface {
	GetCrashAppTarget(ctx context.Context, deploymentID uuid.UUID) (db.GetCrashAppTargetRow, error)
	GetCrashDatabaseTarget(ctx context.Context, containerName string) (db.GetCrashDatabaseTargetRow, error)
	InsertRuntimeEvent(ctx context.Context, arg db.InsertRuntimeEventParams) (int64, error)
	ListCrashAppContainers(ctx context.Context) ([]db.ListCrashAppContainersRow, error)
	ListCrashDatabaseContainers(ctx context.Context) ([]db.ListCrashDatabaseContainersRow, error)
	MaxRuntimeRestartCount(ctx context.Context, containerName string) (int32, error)
	RuntimeEventSince(ctx context.Context, arg db.RuntimeEventSinceParams) (bool, error)
	RuntimeGoneRecorded(ctx context.Context, containerName string) (bool, error)
	SetRuntimeEventLines(ctx context.Context, arg db.SetRuntimeEventLinesParams) error
}

var _ Store = (*db.Queries)(nil)

// Options are the watcher's numbers. A zero field takes the production value.
type Options struct {
	KillWindow     time.Duration // a die this soon after a kill is deliberate (15 s)
	OOMWindow      time.Duration // an oom event this soon before a die means out of memory (10 s)
	LoopCount      int           // dies that make a restart loop (5)
	LoopWindow     time.Duration // ... within this time (5 minutes)
	MinGap         time.Duration // least time between two reads (inspect and logs) of one container (10 s)
	CatchUpEvery   time.Duration // (1 hour)
	MinBackoff     time.Duration // resubscribe back-off (1 s)
	MaxBackoff     time.Duration // (30 s)
	InspectTimeout time.Duration // (5 s)
	LogsTimeout    time.Duration // the whole log read (3 s)
	LogsIdle       time.Duration // a log read ends after this much quiet (400 ms)
	OOMGrace       time.Duration // an unexplained exit 137 is inspected again for this long, in case the oom state arrives after the die (1 s)
	RecentDie      time.Duration // the catch-up leaves a container alone this long after a die event (2 minutes)
}

func (o *Options) defaults() {
	set := func(d *time.Duration, v time.Duration) {
		if *d <= 0 {
			*d = v
		}
	}
	set(&o.KillWindow, 15*time.Second)
	set(&o.OOMWindow, 10*time.Second)
	if o.LoopCount <= 0 {
		o.LoopCount = 5
	}
	set(&o.LoopWindow, 5*time.Minute)
	set(&o.MinGap, 10*time.Second)
	set(&o.CatchUpEvery, time.Hour)
	set(&o.MinBackoff, time.Second)
	set(&o.MaxBackoff, 30*time.Second)
	set(&o.InspectTimeout, 5*time.Second)
	set(&o.LogsTimeout, 3*time.Second)
	set(&o.LogsIdle, 400*time.Millisecond)
	set(&o.OOMGrace, time.Second)
	set(&o.RecentDie, 2*time.Minute)
}

// Watcher records crashes.
type Watcher struct {
	d      deps.Deps
	Docker dockerx.Docker
	Store  Store
	// LoadRedactor builds the redactor for a target (default redactload.ForTarget).
	// Without one that works, the facts are stored without lines.
	LoadRedactor func(ctx context.Context, t obs.Target) (*redact.Redactor, error)
	Now          func() time.Time
	Sleep        func(time.Duration) // the OOM grace waits with it (tests replace it)
	Opt          Options

	mu       sync.Mutex // one recording at a time (events and catch-up)
	st       map[string]*cstate
	catching atomic.Bool
}

// cstate is what the watcher remembers of one container (in memory only).
type cstate struct {
	kill, oom  time.Time
	dies       []time.Time
	loop       bool
	lastRecord time.Time
	lastDie    time.Time
	seen       time.Time
}

// Start subscribes to container events and records crashes until ctx ends.
// main.go already calls it.
func Start(ctx context.Context, d deps.Deps) {
	if d.Docker == nil || d.Q == nil {
		return
	}
	New(d).Run(ctx)
}

// New builds a watcher on the agent's own Docker client and database.
func New(d deps.Deps) *Watcher {
	w := &Watcher{d: d, Docker: d.Docker, Store: d.Q, Now: time.Now, Sleep: time.Sleep, st: map[string]*cstate{}}
	w.LoadRedactor = func(ctx context.Context, t obs.Target) (*redact.Redactor, error) {
		return redactload.ForTarget(ctx, d, t)
	}
	w.Opt.defaults()
	return w
}

// Run is the loop. It returns when ctx ends. A broken event stream is opened
// again with a back-off, and a catch-up runs after every (re)subscribe.
func (w *Watcher) Run(ctx context.Context) {
	w.Opt.defaults()
	backoff := w.Opt.MinBackoff
	hourly := time.NewTicker(w.Opt.CatchUpEvery)
	defer hourly.Stop()
	for ctx.Err() == nil {
		evs, errs := w.Docker.WatchContainerEvents(ctx, map[string]string{contracts.LabelProject: ""})
		w.catchUpAsync(ctx)
		healthy := false
	stream:
		for {
			select {
			case <-ctx.Done():
				return
			case ev, ok := <-evs:
				if !ok {
					break stream
				}
				healthy = true
				w.safely("event", func() { w.Handle(ctx, ev) })
			case <-errs:
				break stream
			case <-hourly.C:
				w.catchUpAsync(ctx)
			}
		}
		if healthy {
			backoff = w.Opt.MinBackoff
		}
		w.d.Log.Warn("crash watcher: the docker event stream ended, resubscribing", "wait", backoff.String())
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, w.Opt.MaxBackoff)
	}
}

func (w *Watcher) catchUpAsync(ctx context.Context) {
	if !w.catching.CompareAndSwap(false, true) {
		return // one catch-up at a time
	}
	go func() {
		defer w.catching.Store(false)
		w.safely("catch-up", func() { w.CatchUp(ctx) })
	}()
}

// safely runs fn and turns a panic into one fixed log line (never the panic's
// text: it could hold a value).
func (w *Watcher) safely(what string, fn func()) {
	defer func() {
		if r := recover(); r != nil {
			w.d.Log.Error("crash watcher: a step panicked and was skipped", "step", what, "type", fmt.Sprintf("%T", r))
		}
	}()
	fn()
}

func (w *Watcher) state(name string) *cstate {
	s := w.st[name]
	if s == nil {
		s = &cstate{}
		w.st[name] = s
	}
	s.seen = w.Now()
	return s
}

// Handle processes one container event.
func (w *Watcher) Handle(ctx context.Context, ev dockerx.ContainerEvent) {
	if ev.Name == "" {
		return
	}
	switch ev.Action {
	case "kill":
		w.mu.Lock()
		w.state(ev.Name).kill = w.Now()
		w.mu.Unlock()
	case "oom":
		w.mu.Lock()
		w.state(ev.Name).oom = w.Now()
		w.mu.Unlock()
	case "die":
		w.onDie(ctx, ev)
	}
}

// target is the row a container maps to.
type target struct {
	t       obs.Target
	appID   uuid.NullUUID
	dbID    uuid.NullUUID
	deploy  uuid.NullUUID
	project uuid.UUID
}

func (t target) isDB() bool { return t.dbID.Valid }

// resolve maps an event's labels to a row, from the database. ok is false for
// anything that is not a live app container or a managed database.
func (w *Watcher) resolve(ctx context.Context, ev dockerx.ContainerEvent) (target, bool) {
	labels := ev.Labels
	appLabel, hasApp := contracts.LabelValue(labels, contracts.LabelApp)
	dbLabel, hasDB := contracts.LabelValue(labels, contracts.LabelDatabase)
	switch {
	case hasApp && hasDB:
		return target{}, false // never both
	case hasApp:
		dep, err := uuid.Parse(contracts.LabelValueOf(labels, contracts.LabelDeployment))
		if err != nil {
			return target{}, false
		}
		row, err := w.Store.GetCrashAppTarget(ctx, dep)
		if err != nil || row.Slug != appLabel || row.ProjectID.String() != contracts.LabelValueOf(labels, contracts.LabelProject) ||
			row.Status != "live" || row.ContainerName.String != ev.Name {
			return target{}, false
		}
		return target{
			t:     obs.Target{Kind: contracts.ObsTargetApp, ID: row.AppID, ProjectID: row.ProjectID},
			appID: uuid.NullUUID{UUID: row.AppID, Valid: true}, deploy: uuid.NullUUID{UUID: row.DeploymentID, Valid: true},
			project: row.ProjectID,
		}, true
	case hasDB && contracts.LabelValueOf(labels, contracts.LabelKind) == contracts.KindDatabase:
		row, err := w.Store.GetCrashDatabaseTarget(ctx, ev.Name)
		if err != nil || row.ID.String() != dbLabel || row.ProjectID.String() != contracts.LabelValueOf(labels, contracts.LabelProject) {
			return target{}, false
		}
		return target{
			t:       obs.Target{Kind: contracts.ObsTargetDatabase, ID: row.ID, ProjectID: row.ProjectID},
			dbID:    uuid.NullUUID{UUID: row.ID, Valid: true},
			project: row.ProjectID,
		}, true
	}
	return target{}, false
}

func (w *Watcher) onDie(ctx context.Context, ev dockerx.ContainerEvent) {
	w.mu.Lock()
	defer w.mu.Unlock()
	now := w.Now()
	st := w.state(ev.Name)
	if !st.kill.IsZero() && now.Sub(st.kill) <= w.Opt.KillWindow {
		return // a deliberate stop
	}
	tgt, ok := w.resolve(ctx, ev)
	if !ok {
		return
	}
	st.lastDie = now
	kept := st.dies[:0]
	for _, t := range st.dies {
		if now.Sub(t) <= w.Opt.LoopWindow {
			kept = append(kept, t)
		}
	}
	st.dies = append(kept, now)
	kind := "exit"
	if len(st.dies) >= w.Opt.LoopCount {
		if st.loop {
			return // the loop already has its row; nothing more until it ends
		}
		st.loop = true
		kind = "restart_loop"
	} else {
		st.loop = false
		if !st.lastRecord.IsZero() && now.Sub(st.lastRecord) < w.Opt.MinGap {
			return // counted for the loop rule, but not read again so soon
		}
	}
	st.lastRecord = now

	at := ev.Time
	if at.IsZero() {
		at = now
	}
	rctx, cancel := context.WithTimeout(ctx, w.Opt.InspectTimeout)
	ri, err := w.Docker.InspectRestart(rctx, ev.Name)
	cancel()
	haveInfo := err == nil && ri.Exists
	oom := !st.oom.IsZero() && now.Sub(st.oom) <= w.Opt.OOMWindow
	if haveInfo && ri.OOMKilled {
		oom = true
	}
	// The kernel kills for memory and Docker says so in two places (the oom
	// event and State.OOMKilled), and either can arrive AFTER the die. An exit 137
	// that nothing explains (no kill we sent, no oom yet) is read again for a
	// moment before it is called a plain exit.
	code137 := (ev.ExitCode != nil && *ev.ExitCode == 137) || (ev.ExitCode == nil && haveInfo && ri.ExitCode == 137)
	if !oom && kind == "exit" && code137 && w.Opt.OOMGrace > 0 {
		// The whole grace, inspects included, is bounded by TIME (twice the grace,
		// about 2 s), not by a step count: a slow daemon must not hold the event
		// loop for ten inspects of InspectTimeout each.
		const step = 100 * time.Millisecond
		budget := 2 * w.Opt.OOMGrace
		gctx, gcancel := context.WithTimeout(ctx, budget)
		start := w.Now()
		for waited := time.Duration(0); waited < w.Opt.OOMGrace && !oom && gctx.Err() == nil && w.Now().Sub(start) < budget; waited += step {
			w.Sleep(step)
			rctx, cancel := context.WithTimeout(gctx, w.Opt.InspectTimeout)
			again, err := w.Docker.InspectRestart(rctx, ev.Name)
			cancel()
			if err == nil && again.Exists && again.OOMKilled {
				oom, ri, haveInfo = true, again, true
			}
		}
		gcancel()
	}
	if kind != "restart_loop" && oom {
		kind = "oom"
	}
	p := db.InsertRuntimeEventParams{
		ProjectID: tgt.project, AppID: tgt.appID, DatabaseID: tgt.dbID, DeploymentID: tgt.deploy,
		ContainerName: ev.Name, Kind: kind, OomKilled: oom, OccurredAt: at,
	}
	if ev.ExitCode != nil {
		p.ExitCode = pgtype.Int4{Int32: int32(*ev.ExitCode), Valid: true}
	} else if haveInfo {
		p.ExitCode = pgtype.Int4{Int32: int32(ri.ExitCode), Valid: true}
	}
	if haveInfo {
		// The count the container will have once the restart policy runs it again,
		// so the catch-up does not mistake this restart for a missed one.
		p.RestartCount = int32(ri.RestartCount)
		if ri.Restarting {
			p.RestartCount++
		}
		if !ri.StartedAt.IsZero() && !ri.FinishedAt.IsZero() && !ri.FinishedAt.Before(ri.StartedAt) {
			p.UptimeSeconds = pgtype.Int4{Int32: int32(ri.FinishedAt.Sub(ri.StartedAt) / time.Second), Valid: true}
		}
	}
	// The facts are written FIRST. Reading and redacting the lines can fail,
	// stall or even crash the agent (an oversized env, a daemon hiccup); the row
	// is already there then, so the catch-up never records it again and a
	// start-up loop is impossible.
	id, err := w.Store.InsertRuntimeEvent(ctx, p)
	if err != nil {
		if ctx.Err() == nil {
			w.d.Log.Warn("crash watcher: a crash could not be recorded", "container", ev.Name, "kind", kind)
		}
		return
	}
	hasLines := w.attachLines(ctx, id, tgt, ev.Name)
	w.d.Log.Info("crash recorded", "container", ev.Name, "kind", kind, "database", tgt.isDB(), "lines", hasLines)
}

// attachLines adds the redacted last lines to a row that already exists. Any
// failure leaves the row as it is: facts without lines.
func (w *Watcher) attachLines(ctx context.Context, id int64, tgt target, name string) (added bool) {
	defer func() {
		if r := recover(); r != nil { // never the panic's text: it could hold a log line
			w.d.Log.Error("crash watcher: reading the last lines panicked, the row keeps its facts only", "type", fmt.Sprintf("%T", r))
			added = false
		}
	}()
	lines := w.lastLines(ctx, tgt, name)
	if !lines.Valid {
		return false
	}
	if err := w.Store.SetRuntimeEventLines(ctx, db.SetRuntimeEventLinesParams{LastLines: lines.String, ID: id}); err != nil {
		if ctx.Err() == nil {
			w.d.Log.Warn("crash watcher: last lines could not be stored", "container", name)
		}
		return false
	}
	return true
}

// lastLines reads the container's last lines, redacts them with the target's
// values and returns at most 4 KB. Without a working redactor the answer is "no
// lines": the facts are still stored.
func (w *Watcher) lastLines(ctx context.Context, tgt target, name string) pgtype.Text {
	if w.LoadRedactor == nil {
		return pgtype.Text{}
	}
	lctx, cancel := context.WithTimeout(ctx, w.Opt.LogsTimeout)
	defer cancel()
	red, err := w.LoadRedactor(lctx, tgt.t)
	if err != nil || red == nil {
		return pgtype.Text{}
	}
	// The container's own values too: after an env edit without a redeploy it
	// still prints the old ones. A container that is gone, or that cannot be
	// inspected, gets no lines (its facts are stored already).
	red, exists, err := redactload.WithContainer(lctx, w.Docker, name, red)
	if err != nil || !exists || red == nil {
		return pgtype.Text{}
	}
	lines, errs := w.Docker.FollowLogs(lctx, name, time.Time{}, contracts.ObsCrashLines)
	var out []string
	idle := time.NewTimer(w.Opt.LogsIdle)
	defer idle.Stop()
collect:
	for len(out) < contracts.ObsCrashLines {
		select {
		case l, ok := <-lines:
			if !ok {
				break collect
			}
			out = append(out, strings.ReplaceAll(rawredact.Line(red, l.Text, l.Truncated), "\x00", ""))
			if !idle.Stop() {
				select {
				case <-idle.C:
				default:
				}
			}
			idle.Reset(w.Opt.LogsIdle)
		case <-idle.C:
			break collect
		case <-lctx.Done():
			break collect
		}
	}
	cancel()
	select {
	case <-errs: // a missing container: no lines
	default:
	}
	return fit(out)
}

// fit joins the newest lines that fit in 4096 bytes. Nothing when there are none.
func fit(lines []string) pgtype.Text {
	const max = 4096
	size, from := 0, len(lines)
	for from > 0 {
		add := len(lines[from-1])
		if from < len(lines) {
			add++ // the newline between this line and the next
		}
		if size+add > max {
			break
		}
		size += add
		from--
	}
	if from == len(lines) {
		return pgtype.Text{}
	}
	return pgtype.Text{String: strings.Join(lines[from:], "\n"), Valid: true}
}

// CatchUp compares Docker with what is recorded for every live app container
// and every ready database, and writes the rows that are missing. It is safe to
// run at any time and as often as you like: it never records the same thing
// twice.
func (w *Watcher) CatchUp(ctx context.Context) {
	apps, aerr := w.Store.ListCrashAppContainers(ctx)
	dbs, derr := w.Store.ListCrashDatabaseContainers(ctx)
	if aerr != nil && derr != nil {
		return
	}
	for _, a := range apps {
		if ctx.Err() != nil {
			return
		}
		t := target{
			t:     obs.Target{Kind: contracts.ObsTargetApp, ID: a.AppID, ProjectID: a.ProjectID},
			appID: uuid.NullUUID{UUID: a.AppID, Valid: true}, deploy: uuid.NullUUID{UUID: a.DeploymentID, Valid: true},
			project: a.ProjectID,
		}
		w.safely("catch-up app", func() { w.catchOne(ctx, t, a.ContainerName.String) })
	}
	for _, x := range dbs {
		if ctx.Err() != nil {
			return
		}
		t := target{
			t:    obs.Target{Kind: contracts.ObsTargetDatabase, ID: x.ID, ProjectID: x.ProjectID},
			dbID: uuid.NullUUID{UUID: x.ID, Valid: true}, project: x.ProjectID,
		}
		w.safely("catch-up database", func() { w.catchOne(ctx, t, x.ContainerName.String) })
	}
	w.mu.Lock()
	for name, s := range w.st { // forget containers that have been quiet for a day
		if w.Now().Sub(s.seen) > 24*time.Hour {
			delete(w.st, name)
		}
	}
	w.mu.Unlock()
}

func (w *Watcher) catchOne(ctx context.Context, tgt target, name string) {
	if name == "" {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	now := w.Now()
	st := w.state(name)
	if !st.lastDie.IsZero() && now.Sub(st.lastDie) < w.Opt.RecentDie {
		return // its die event is being handled
	}
	rctx, cancel := context.WithTimeout(ctx, w.Opt.InspectTimeout)
	ri, err := w.Docker.InspectRestart(rctx, name)
	cancel()
	if err != nil {
		return
	}
	p := db.InsertRuntimeEventParams{
		ProjectID: tgt.project, AppID: tgt.appID, DatabaseID: tgt.dbID, DeploymentID: tgt.deploy,
		ContainerName: name, Kind: "exit", OccurredAt: now,
	}
	wantLines := false
	switch {
	case !ri.Exists:
		// The container is gone though the row says it should run. Once.
		if rec, err := w.Store.RuntimeGoneRecorded(ctx, name); err != nil || rec {
			return
		}
		max, err := w.Store.MaxRuntimeRestartCount(ctx, name)
		if err != nil {
			return
		}
		p.RestartCount = max
	case !ri.Running && !ri.Restarting:
		at := ri.FinishedAt
		if at.IsZero() {
			at = now
		}
		// A stop this process saw as deliberate (a kill just before) is not a crash.
		if !st.kill.IsZero() && at.Sub(st.kill).Abs() <= w.Opt.KillWindow {
			return
		}
		if rec, err := w.Store.RuntimeEventSince(ctx, db.RuntimeEventSinceParams{ContainerName: name, Since: at.Add(-5 * time.Second)}); err != nil || rec {
			return
		}
		p.OccurredAt, p.OomKilled, p.RestartCount = at, ri.OOMKilled, int32(ri.RestartCount)
		p.ExitCode = pgtype.Int4{Int32: int32(ri.ExitCode), Valid: true}
		if ri.OOMKilled {
			p.Kind = "oom"
		}
		if !ri.StartedAt.IsZero() && !ri.FinishedAt.Before(ri.StartedAt) {
			p.UptimeSeconds = pgtype.Int4{Int32: int32(ri.FinishedAt.Sub(ri.StartedAt) / time.Second), Valid: true}
		}
		wantLines = true
	default:
		max, err := w.Store.MaxRuntimeRestartCount(ctx, name)
		if err != nil || ri.RestartCount <= int(max) {
			return
		}
		p.Kind, p.RestartCount = "missed", int32(ri.RestartCount)
		p.ExitCode = pgtype.Int4{Int32: int32(ri.ExitCode), Valid: true}
		if !ri.FinishedAt.IsZero() {
			p.OccurredAt = ri.FinishedAt
		}
	}
	id, err2 := w.Store.InsertRuntimeEvent(ctx, p)
	if err2 != nil {
		if !errors.Is(err2, context.Canceled) {
			w.d.Log.Warn("crash watcher: a catch-up row could not be recorded", "container", name, "kind", p.Kind)
		}
		return
	}
	if wantLines { // after the row exists: a failure here can never cause a second row
		w.attachLines(ctx, id, tgt, name)
	}
	w.d.Log.Info("crash recorded by catch-up", "container", name, "kind", p.Kind, "database", tgt.isDB())
}
