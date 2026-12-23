package dockerx

import (
	"context"
	"time"
)

// Observability additions to the Fake. Everything is in memory; a test fills the
// exported fields and calls Emit*.

// FakeObs is the state behind FollowLogs, WatchContainerEvents, InspectRestart
// and DiskUsage. It lives in Fake.Obs so fake.go gains one field only.
type FakeObs struct {
	// Logs are the lines FollowLogs sends for a container name before it ends or
	// goes quiet. Tail picks the last N of them (negative: all).
	Logs map[string][]LogLine
	// KeepOpen makes FollowLogs wait for the context after the lines instead of
	// closing (a running container); EmitLog then appends live lines.
	KeepOpen bool
	// Restarts is what InspectRestart returns per container name.
	Restarts map[string]RestartInfo
	// Usage is what DiskUsage returns.
	Usage DiskUsage
	// Env is what InspectEnv returns per container name (a name that is not here
	// does not exist). EnvErr makes InspectEnv fail for a name.
	Env    map[string][]EnvVar
	EnvErr map[string]error

	followers []*fakeFollower
	listeners []*fakeEventListener
}

type fakeFollower struct {
	name  string
	lines chan LogLine
}

type fakeEventListener struct {
	labels map[string]string
	events chan ContainerEvent
	errs   chan error
}

func (f *Fake) FollowLogs(ctx context.Context, name string, since time.Time, tail int) (<-chan LogLine, <-chan error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make(chan LogLine, 1024)
	errs := make(chan error, 1)
	if err := f.begin("FollowLogs", name); err != nil {
		errs <- err
		close(out)
		return out, errs
	}
	all := f.Obs.Logs[name]
	switch {
	case tail < 0: // all
	case tail == 0:
		all = nil
	case len(all) > tail:
		all = all[len(all)-tail:]
	}
	for _, l := range all {
		if since.IsZero() || !l.TS.Before(since) {
			out <- l
		}
	}
	if !f.Obs.KeepOpen {
		close(out)
		return out, errs
	}
	fl := &fakeFollower{name: name, lines: out}
	f.Obs.followers = append(f.Obs.followers, fl)
	go func() {
		<-ctx.Done()
		f.mu.Lock()
		defer f.mu.Unlock()
		for i, x := range f.Obs.followers {
			if x == fl {
				f.Obs.followers = append(f.Obs.followers[:i], f.Obs.followers[i+1:]...)
				close(out)
				return
			}
		}
	}()
	return out, errs
}

// SetLogs replaces the lines FollowLogs sends for a container name (safe while
// a tail is running). SetRunning makes InspectState report the container as
// running (or stopped), creating it when needed.
func (f *Fake) SetLogs(name string, lines []LogLine) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.init()
	if f.Obs.Logs == nil {
		f.Obs.Logs = map[string][]LogLine{}
	}
	f.Obs.Logs[name] = lines
}

// SetRunning marks a container as existing and running (or stopped).
func (f *Fake) SetRunning(name string, running bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.init()
	c, ok := f.Containers[name]
	if !ok {
		c = &FakeContainer{ID: "id-" + name}
		f.Containers[name] = c
	}
	c.Running = running
}

// EmitLog delivers a live line to every open follower of name.
func (f *Fake) EmitLog(name string, l LogLine) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, fl := range f.Obs.followers {
		if fl.name == name {
			select {
			case fl.lines <- l:
			default: // a full buffer drops, like a slow reader would
			}
		}
	}
}

// EndLogs closes every open follower of name, as a removed container does.
func (f *Fake) EndLogs(name string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	kept := f.Obs.followers[:0]
	for _, fl := range f.Obs.followers {
		if fl.name == name {
			close(fl.lines)
			continue
		}
		kept = append(kept, fl)
	}
	f.Obs.followers = kept
}

func (f *Fake) WatchContainerEvents(ctx context.Context, labels map[string]string) (<-chan ContainerEvent, <-chan error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	l := &fakeEventListener{labels: labels, events: make(chan ContainerEvent, 64), errs: make(chan error, 1)}
	if err := f.begin("WatchContainerEvents"); err != nil {
		l.errs <- err
		return l.events, l.errs
	}
	f.Obs.listeners = append(f.Obs.listeners, l)
	return l.events, l.errs
}

// EmitEvent delivers ev to every listener whose labels it carries.
func (f *Fake) EmitEvent(ev ContainerEvent) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, l := range f.Obs.listeners {
		ok := true
		for k, v := range l.labels {
			if got, has := ev.Labels[k]; !has || (v != "" && got != v) {
				ok = false
			}
		}
		if ok {
			l.events <- ev
		}
	}
}

// BreakEvents fails every event listener with err, as a dropped stream would.
func (f *Fake) BreakEvents(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, l := range f.Obs.listeners {
		l.errs <- err
	}
	f.Obs.listeners = nil
}

func (f *Fake) InspectRestart(_ context.Context, name string) (RestartInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("InspectRestart", name); err != nil {
		return RestartInfo{}, err
	}
	return f.Obs.Restarts[name], nil
}

func (f *Fake) DiskUsage(_ context.Context) (DiskUsage, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("DiskUsage"); err != nil {
		return DiskUsage{}, err
	}
	return f.Obs.Usage, nil
}

func (f *Fake) InspectEnv(_ context.Context, name string) (ContainerEnv, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("InspectEnv", name); err != nil {
		return ContainerEnv{}, err
	}
	if err := f.Obs.EnvErr[name]; err != nil {
		return ContainerEnv{}, err
	}
	env, ok := f.Obs.Env[name]
	if !ok { // a container the fake knows (or that has logs) exists, with no extra variables
		_, ok = f.Containers[name]
	}
	if !ok {
		_, ok = f.Obs.Logs[name]
	}
	return ContainerEnv{Exists: ok, Env: env}, nil
}

// SetEnv makes InspectEnv report a container with these variables.
func (f *Fake) SetEnv(name string, env ...EnvVar) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.init()
	if f.Obs.Env == nil {
		f.Obs.Env = map[string][]EnvVar{}
	}
	f.Obs.Env[name] = env
}
