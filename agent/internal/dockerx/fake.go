package dockerx

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"sync"
	"time"
)

// Fake is an in-memory Docker for tests in every package. It records each call
// in Calls ("Method arg ...") and can be told to fail or to behave a certain way.
// The zero value is ready to use.
type Fake struct {
	mu sync.Mutex

	// Calls is the ordered log of calls, e.g. "EnsureNetwork proj_x".
	Calls []string
	// Networks maps name to the NetworkSpec it was made from.
	Networks map[string]NetworkSpec
	// Containers by name.
	Containers map[string]*FakeContainer
	// Specs keeps every spec passed to CreateAndStart, RunProbe and RunOneOff, in order.
	Specs []ContainerSpec
	// Pulled lists refs pulled (the password is never recorded).
	Pulled []string
	// ImageUsers maps ref to Config.User for InspectImageUser ("" = root).
	ImageUsers map[string]string
	// ImagePasswd and ImageGroup map ref to the image's /etc/passwd and
	// /etc/group for ImageAccounts (absent = the image has no such file).
	ImagePasswd, ImageGroup map[string]string
	// Images is the set of local images; PullImage adds, RemoveImage removes.
	Images map[string]bool

	// ConnectNetworkProblem, if set, makes RunConnector fail with it, like the real one
	// does when modulo_connect is missing or on the wrong subnet.
	ConnectNetworkProblem string

	// Fail maps a method name ("PullImage") to an error returned by every call to it.
	Fail map[string]error
	// ProbeExit is the exit code RunProbe returns (default 0). ProbeLogs is its output.
	ProbeExit int
	ProbeLogs string
	// ProbeFunc, if set, replaces the two fields above.
	ProbeFunc func(spec ContainerSpec) (int, string, error)
	// OneOffExit and OneOffLogs are the same for RunOneOff.
	OneOffExit int
	OneOffLogs string
	// OneOffFunc, if set, replaces the two fields above.
	OneOffFunc func(spec ContainerSpec) (int, string, error)
	// NextState, if set for a container name, is returned by InspectState instead of the default.
	NextState map[string]ContainerState

	// Volumes by name. EnsureVolume adds, RemoveVolume removes.
	Volumes map[string]FakeVolume
	// VolumeBytes is what VolumeSizes reports per volume name.
	VolumeBytes map[string]int64
	// Health overrides a container's health in InspectState by container name.
	// Without an entry a container with a Healthcheck reports "healthy".
	Health map[string]string
	// VolumesRemovedByRemove lists volumes that Remove (NOT RemoveKeepVolumes)
	// dropped because the removed container mounted them. Database tests assert it
	// stays empty: Remove with volumes is the one call that can lose data.
	VolumesRemovedByRemove []string
	// ExecCalls records every Exec (stdin and env are kept for assertions; real
	// code must keep secrets out of env except REDISCLI_AUTH).
	ExecCalls []FakeExec
	// ExecFunc, if set, answers Exec. Without it Exec returns exit 0 and no output.
	ExecFunc func(call FakeExec) (exitCode int, out string, err error)
	// OneShotCalls records every RunOneShot.
	OneShotCalls []FakeOneShot
	// OneShotFunc, if set, answers RunOneShot. Without it: exit 0, no output.
	OneShotFunc func(call FakeOneShot) (stdout []byte, exitCode int, err error)

	// OneShotStreamCalls records every RunOneShotStream (stdin is read to the end and kept).
	OneShotStreamCalls []FakeOneShot
	// OneShotStreamFunc, if set, answers RunOneShotStream: it receives the call and
	// the writer, and returns the exit code. Without it: exit 0, no output.
	OneShotStreamFunc func(ctx context.Context, call FakeOneShot, stdout io.Writer) (exitCode int, err error)
	// OneShotStreamBothFunc, if set, answers RunOneShotStreamBoth with both writers.
	// Without it RunOneShotStreamBoth uses OneShotStreamFunc (stdout only), and
	// without that returns exit 0. Calls are recorded in OneShotStreamCalls.
	OneShotStreamBothFunc func(ctx context.Context, call FakeOneShot, stdout, stderr io.Writer) (exitCode int, err error)

	// Obs is the observability state (log follow, container events, restart info, disk usage); see fake_obs.go.
	Obs FakeObs

	watchers []*fakeWatcher
	seq      int
}

// FakeVolume is a volume the Fake holds.
type FakeVolume struct {
	Labels map[string]string
}

// FakeExec is one recorded Exec call.
type FakeExec struct {
	Container string
	Cmd       []string
	Stdin     string
	Env       []string
	MaxOut    int64
}

// FakeOneShot is one recorded RunOneShot call.
type FakeOneShot struct {
	Spec     ContainerSpec
	Stdin    []byte
	MaxOut   int64
	Deadline time.Duration
}

type fakeWatcher struct {
	name   string
	starts chan struct{}
	errs   chan error
}

// FakeContainer is a container the Fake created.
type FakeContainer struct {
	ID       string
	Spec     ContainerSpec
	Running  bool
	Networks map[string]bool
}

func (f *Fake) init() {
	// Each map is created on its own so a test can pre-fill Fail, Images,
	// ImageUsers or NextState before the first call.
	if f.Networks == nil {
		f.Networks = map[string]NetworkSpec{}
	}
	if f.Containers == nil {
		f.Containers = map[string]*FakeContainer{}
	}
	if f.ImageUsers == nil {
		f.ImageUsers = map[string]string{}
	}
	if f.Images == nil {
		f.Images = map[string]bool{}
	}
	if f.Fail == nil {
		f.Fail = map[string]error{}
	}
	if f.NextState == nil {
		f.NextState = map[string]ContainerState{}
	}
	if f.Volumes == nil {
		f.Volumes = map[string]FakeVolume{}
	}
	if f.VolumeBytes == nil {
		f.VolumeBytes = map[string]int64{}
	}
	if f.Health == nil {
		f.Health = map[string]string{}
	}
}

// begin records a call and returns the injected error for it, if any. Callers hold f.mu.
func (f *Fake) begin(method string, args ...string) error {
	f.init()
	f.Calls = append(f.Calls, strings.TrimSpace(method+" "+strings.Join(args, " ")))
	return f.Fail[method]
}

// CallsTo returns the recorded calls whose method is method.
func (f *Fake) CallsTo(method string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, c := range f.Calls {
		if c == method || strings.HasPrefix(c, method+" ") {
			out = append(out, c)
		}
	}
	return out
}

// RunningNames returns the names of running containers, sorted.
func (f *Fake) RunningNames() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for n, c := range f.Containers {
		if c.Running {
			out = append(out, n)
		}
	}
	sort.Strings(out)
	return out
}

func (f *Fake) EnsureNetwork(_ context.Context, n NetworkSpec) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	name := NetworkName(n.ProjectID)
	if err := f.begin("EnsureNetwork", name); err != nil {
		return false, err
	}
	if _, err := ProjectSubnet(n.SubnetIndex); err != nil {
		return false, err
	}
	if _, ok := f.Networks[name]; ok {
		return false, nil
	}
	f.Networks[name] = n
	return true, nil
}

func (f *Fake) RemoveNetwork(_ context.Context, name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("RemoveNetwork", name); err != nil {
		return err
	}
	delete(f.Networks, name)
	return nil
}

func (f *Fake) ConnectNetwork(_ context.Context, container, network string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("ConnectNetwork", container, network); err != nil {
		return err
	}
	if _, ok := f.Networks[network]; !ok {
		return fmt.Errorf("fake: no such network %s", network)
	}
	c, ok := f.Containers[container]
	if !ok {
		// Platform containers (traefik) are not created through the fake.
		c = &FakeContainer{ID: "fake-" + container, Running: true, Networks: map[string]bool{}}
		f.Containers[container] = c
	}
	if c.Networks == nil {
		c.Networks = map[string]bool{}
	}
	c.Networks[network] = true
	return nil
}

func (f *Fake) DisconnectNetwork(_ context.Context, container, network string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("DisconnectNetwork", container, network); err != nil {
		return err
	}
	if c, ok := f.Containers[container]; ok {
		delete(c.Networks, network)
	}
	return nil
}

func (f *Fake) PullImage(_ context.Context, ref string, _ PullAuth) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("PullImage", ref); err != nil {
		return err
	}
	f.Pulled = append(f.Pulled, ref)
	f.Images[ref] = true
	return nil
}

func (f *Fake) ImageExists(_ context.Context, ref string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("ImageExists", ref); err != nil {
		return false, err
	}
	return f.Images[ref], nil
}

func (f *Fake) InspectImageUser(_ context.Context, ref string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("InspectImageUser", ref); err != nil {
		return "", err
	}
	return f.ImageUsers[ref], nil
}

func (f *Fake) ImageAccounts(_ context.Context, ref string) ([]byte, []byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("ImageAccounts", ref); err != nil {
		return nil, nil, err
	}
	var pw, gr []byte
	if s, ok := f.ImagePasswd[ref]; ok {
		pw = []byte(s)
	}
	if s, ok := f.ImageGroup[ref]; ok {
		gr = []byte(s)
	}
	return pw, gr, nil
}

func (f *Fake) CreateAndStart(_ context.Context, spec ContainerSpec) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("CreateAndStart", spec.Name); err != nil {
		return "", err
	}
	if _, ok := f.Containers[spec.Name]; ok && f.Containers[spec.Name].Spec.Name != "" {
		return "", fmt.Errorf("fake: container %s already exists", spec.Name)
	}
	if _, ok := f.Networks[spec.Network]; !ok {
		return "", fmt.Errorf("fake: no such network %s", spec.Network)
	}
	f.seq++
	id := fmt.Sprintf("fakeid%04d", f.seq)
	for _, m := range spec.Mounts {
		// Docker creates a missing named volume (without labels) on first use.
		if !strings.HasPrefix(m.Source, "/") && m.Source != "" {
			if _, ok := f.Volumes[m.Source]; !ok {
				f.Volumes[m.Source] = FakeVolume{Labels: map[string]string{}}
			}
		}
	}
	f.Containers[spec.Name] = &FakeContainer{ID: id, Spec: spec, Running: true, Networks: map[string]bool{spec.Network: true}}
	f.Specs = append(f.Specs, spec)
	return id, nil
}

func (f *Fake) Stop(_ context.Context, name string, _ time.Duration) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("Stop", name); err != nil {
		return err
	}
	if c, ok := f.Containers[name]; ok {
		c.Running = false
	}
	return nil
}

func (f *Fake) Remove(_ context.Context, name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("Remove", name); err != nil {
		return err
	}
	if c, ok := f.Containers[name]; ok {
		// Remove passes RemoveVolumes: true on the real client. Mirror the worst
		// case so a database test that calls it fails on the missing volume.
		for _, m := range c.Spec.Mounts {
			if _, ok := f.Volumes[m.Source]; ok {
				delete(f.Volumes, m.Source)
				f.VolumesRemovedByRemove = append(f.VolumesRemovedByRemove, m.Source)
			}
		}
	}
	delete(f.Containers, name)
	return nil
}

func (f *Fake) InspectState(_ context.Context, name string) (ContainerState, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("InspectState", name); err != nil {
		return ContainerState{}, err
	}
	if st, ok := f.NextState[name]; ok {
		return st, nil
	}
	c, ok := f.Containers[name]
	if !ok {
		return ContainerState{}, nil
	}
	st := ContainerState{Exists: true, Running: c.Running, ID: c.ID, Status: "exited"}
	if c.Running {
		st.Status = "running"
	}
	if h, ok := f.Health[name]; ok {
		st.Health = h
	} else if c.Spec.Healthcheck != nil && c.Running {
		st.Health = "healthy"
	}
	return st, nil
}

func (f *Fake) RunProbe(_ context.Context, spec ContainerSpec) (int, string, error) {
	f.mu.Lock()
	if err := f.begin("RunProbe", spec.Name); err != nil {
		f.mu.Unlock()
		return 0, "", err
	}
	f.Specs = append(f.Specs, spec)
	fn, exit, logs := f.ProbeFunc, f.ProbeExit, f.ProbeLogs
	f.mu.Unlock()
	if fn != nil {
		// Run without the lock: a real probe takes seconds, and the deploy
		// code inspects the app container while it runs.
		return fn(spec)
	}
	return exit, logs, nil
}

func (f *Fake) ListByLabel(_ context.Context, labels map[string]string) ([]ContainerInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("ListByLabel"); err != nil {
		return nil, err
	}
	var out []ContainerInfo
	for name, c := range f.Containers {
		match := true
		for k, v := range labels {
			// An empty value means "has this label", like the real client.
			if _, has := c.Spec.Labels[k]; !has || (v != "" && c.Spec.Labels[k] != v) {
				match = false
			}
		}
		if !match {
			continue
		}
		ci := ContainerInfo{ID: c.ID, Name: name, Image: c.Spec.Image, Labels: c.Spec.Labels, Running: c.Running}
		for n := range c.Networks {
			ci.Networks = append(ci.Networks, n)
		}
		sort.Strings(ci.Networks)
		out = append(out, ci)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

func (f *Fake) RemoveImage(_ context.Context, ref string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("RemoveImage", ref); err != nil {
		return err
	}
	delete(f.Images, ref)
	return nil
}

func (f *Fake) RunOneOff(_ context.Context, spec ContainerSpec) (int, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("RunOneOff", spec.Name); err != nil {
		return 0, "", err
	}
	f.Specs = append(f.Specs, spec)
	if f.OneOffFunc != nil {
		return f.OneOffFunc(spec)
	}
	return f.OneOffExit, f.OneOffLogs, nil
}

func (f *Fake) StartContainer(_ context.Context, name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("StartContainer", name); err != nil {
		return err
	}
	if c, ok := f.Containers[name]; ok {
		c.Running = true
	} else {
		f.Containers[name] = &FakeContainer{ID: "fake-" + name, Running: true, Networks: map[string]bool{}}
	}
	return nil
}

func (f *Fake) StopContainer(_ context.Context, name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("StopContainer", name); err != nil {
		return err
	}
	if c, ok := f.Containers[name]; ok {
		c.Running = false
	}
	return nil
}

var _ Docker = (*Fake)(nil)

// WatchStarts subscribes to starts of name. Use EmitStart and BreakWatches to
// drive it. Fail["WatchStarts"] makes the stream fail at once.
func (f *Fake) WatchStarts(ctx context.Context, name string) (<-chan struct{}, <-chan error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.init()
	w := &fakeWatcher{name: name, starts: make(chan struct{}, 16), errs: make(chan error, 1)}
	if err := f.begin("WatchStarts", name); err != nil {
		w.errs <- err
		return w.starts, w.errs
	}
	f.watchers = append(f.watchers, w)
	return w.starts, w.errs
}

// EmitStart delivers a start event for name to every open watcher of it.
func (f *Fake) EmitStart(name string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, w := range f.watchers {
		if w.name == name {
			w.starts <- struct{}{}
		}
	}
}

// BreakWatches fails every open watcher with err, as a dropped event stream would.
func (f *Fake) BreakWatches(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, w := range f.watchers {
		w.errs <- err
	}
	f.watchers = nil
}

// RunConnector records the connector, creating it through CreateAndStart's
// bookkeeping with the fixed hardened spec so tests can assert on f.Specs.
func (f *Fake) RunConnector(ctx context.Context, spec ConnectorSpec) error {
	f.mu.Lock()
	if err := f.begin("RunConnector", spec.Name); err != nil {
		f.mu.Unlock()
		return err
	}
	if f.ConnectNetworkProblem != "" {
		f.mu.Unlock()
		return errors.New(f.ConnectNetworkProblem)
	}
	// modulo_connect is a compose network that always exists; the same name is replaced.
	if _, ok := f.Networks[ConnectNetwork()]; !ok {
		f.Networks[ConnectNetwork()] = NetworkSpec{}
	}
	delete(f.Containers, spec.Name)
	f.mu.Unlock()
	_, err := f.CreateAndStart(ctx, spec.Hardened())
	return err
}

func (f *Fake) RemoveConnector(ctx context.Context, name string) error {
	f.mu.Lock()
	if err := f.begin("RemoveConnector", name); err != nil {
		f.mu.Unlock()
		return err
	}
	f.mu.Unlock()
	return f.Remove(ctx, name)
}

func (f *Fake) ConnectorRunning(_ context.Context, name string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("ConnectorRunning", name); err != nil {
		return false, err
	}
	c, ok := f.Containers[name]
	return ok && c.Running, nil
}

// --- Volumes, keep-volume removal, exec and one-shot. ---

func (f *Fake) EnsureVolume(_ context.Context, name string, labels map[string]string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("EnsureVolume", name); err != nil {
		return err
	}
	if v, ok := f.Volumes[name]; ok {
		for k, want := range labels {
			if got, has := v.Labels[k]; !has || got != want {
				return fmt.Errorf("fake: volume %s exists but its label %s does not match", name, k)
			}
		}
	} else {
		l := map[string]string{}
		for k, v := range labels {
			l[k] = v
		}
		f.Volumes[name] = FakeVolume{Labels: l}
	}
	return nil
}

func (f *Fake) VolumeExists(_ context.Context, name string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("VolumeExists", name); err != nil {
		return false, err
	}
	_, ok := f.Volumes[name]
	return ok, nil
}

func (f *Fake) RemoveVolume(_ context.Context, name string, requireLabel map[string]string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("RemoveVolume", name); err != nil {
		return err
	}
	v, ok := f.Volumes[name]
	if !ok {
		return nil
	}
	for k, want := range requireLabel {
		if got, has := v.Labels[k]; !has || (want != "" && got != want) {
			return fmt.Errorf("fake: refusing to remove volume %s: label %s does not match", name, k)
		}
	}
	delete(f.Volumes, name)
	return nil
}

func (f *Fake) VolumeSizes(_ context.Context, labelKey string) (map[string]int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("VolumeSizes", labelKey); err != nil {
		return nil, err
	}
	out := map[string]int64{}
	for name, v := range f.Volumes {
		if _, has := v.Labels[labelKey]; has {
			out[name] = f.VolumeBytes[name]
		}
	}
	return out, nil
}

func (f *Fake) RemoveKeepVolumes(_ context.Context, name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("RemoveKeepVolumes", name); err != nil {
		return err
	}
	delete(f.Containers, name)
	return nil
}

func (f *Fake) Exec(_ context.Context, name string, cmd []string, stdin io.Reader, env []string, maxOut int64) (int, string, error) {
	var in string
	if stdin != nil {
		b, err := io.ReadAll(stdin)
		if err != nil {
			return 0, "", err
		}
		in = string(b)
	}
	f.mu.Lock()
	if err := f.begin("Exec", name); err != nil {
		f.mu.Unlock()
		return 0, "", err
	}
	call := FakeExec{Container: name, Cmd: append([]string(nil), cmd...), Stdin: in, Env: append([]string(nil), env...), MaxOut: maxOut}
	f.ExecCalls = append(f.ExecCalls, call)
	fn := f.ExecFunc
	c, ok := f.Containers[name]
	running := ok && c.Running
	f.mu.Unlock()
	if !running {
		return 0, "", fmt.Errorf("fake: container %s is not running", name)
	}
	if fn != nil {
		return fn(call)
	}
	return 0, "", nil
}

func (f *Fake) RunOneShotStream(ctx context.Context, spec ContainerSpec, stdin io.Reader, stdout io.Writer, deadline time.Duration) (int, error) {
	return f.runStream(ctx, spec, stdin, stdout, nil, deadline)
}

func (f *Fake) RunOneShotStreamBoth(ctx context.Context, spec ContainerSpec, stdin io.Reader, stdout, stderr io.Writer, deadline time.Duration) (int, error) {
	return f.runStream(ctx, spec, stdin, stdout, stderr, deadline)
}

func (f *Fake) runStream(ctx context.Context, spec ContainerSpec, stdin io.Reader, stdout, stderr io.Writer, deadline time.Duration) (int, error) {
	if deadline <= 0 {
		return 0, errors.New("one-shot: deadline must be positive")
	}
	var in []byte
	if stdin != nil {
		var err error
		if in, err = io.ReadAll(stdin); err != nil {
			return 0, fmt.Errorf("one-shot %s: reading stdin failed", spec.Name)
		}
	}
	f.mu.Lock()
	if err := f.begin("RunOneShotStream", spec.Name); err != nil {
		f.mu.Unlock()
		return 0, err
	}
	call := FakeOneShot{Spec: spec, Stdin: in, Deadline: deadline}
	f.OneShotStreamCalls = append(f.OneShotStreamCalls, call)
	f.Specs = append(f.Specs, spec)
	fn := f.OneShotStreamFunc
	both := f.OneShotStreamBothFunc
	f.mu.Unlock()
	if stderr == nil || both == nil {
		both = nil
	}
	if fn == nil && both == nil {
		return 0, nil
	}
	rctx, cancel := context.WithTimeout(ctx, deadline)
	defer cancel()
	tw := &trackWriter{w: stdout}
	var code int
	var err error
	var ew *trackWriter
	if both != nil {
		ew = &trackWriter{w: stderr}
		code, err = both(rctx, call, tw, ew)
	} else {
		code, err = fn(rctx, call, tw)
	}
	if tw.err != nil {
		return 0, fmt.Errorf("one-shot %s: %w: %w", spec.Name, ErrOneShotWrite, tw.err)
	}
	if ew != nil && ew.err != nil {
		return 0, fmt.Errorf("one-shot %s: %w: %w", spec.Name, ErrOneShotWrite, ew.err)
	}
	switch {
	case err == nil && rctx.Err() != nil && ctx.Err() == nil:
		return 0, ErrOneShotDeadline
	case err != nil && errors.Is(err, ErrOneShotWrite):
		return 0, err
	}
	return code, err
}

func (f *Fake) RunOneShot(_ context.Context, spec ContainerSpec, stdin []byte, maxOut int64, deadline time.Duration) ([]byte, int, error) {
	f.mu.Lock()
	if err := f.begin("RunOneShot", spec.Name); err != nil {
		f.mu.Unlock()
		return nil, 0, err
	}
	call := FakeOneShot{Spec: spec, Stdin: append([]byte(nil), stdin...), MaxOut: maxOut, Deadline: deadline}
	f.OneShotCalls = append(f.OneShotCalls, call)
	f.Specs = append(f.Specs, spec)
	fn := f.OneShotFunc
	f.mu.Unlock()
	if fn != nil {
		return fn(call)
	}
	return nil, 0, nil
}
