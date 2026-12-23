package dockerx

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/ashis05/modulo/contracts"
	"io"
	"net/netip"
	pathpkg "path"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/api/types/registry"
	"github.com/moby/moby/client"
)

// The real Docker client. It is the only file in the agent that imports the
// Docker SDK, and it maps every ContainerSpec field to the Docker API with no
// defaults of its own beyond the two noted on CreateAndStart.

// NofileLimit is the open-files ulimit every app and probe gets.
const NofileLimit = 4096

// Client talks to the Docker daemon on the socket (DOCKER_HOST or the default).
type Client struct {
	c *client.Client
	// PullRetries and PullBackoff control the "connection refused" retry in
	// PullImage (the registry can be restarting for garbage collection).
	PullRetries int
	PullBackoff time.Duration

	// Cleanups of abandoned one-shot creates (oneshot.go). The window and
	// interval fields override the defaults in tests.
	reapers      sync.WaitGroup
	closed       atomic.Bool
	reapWindow   time.Duration
	reapInterval time.Duration
}

var _ Docker = (*Client)(nil)

// New connects with the environment's settings and negotiates the API version.
func New() (*Client, error) {
	c, err := client.New(client.FromEnv, client.WithAPIVersionNegotiation())
	if err != nil {
		return nil, fmt.Errorf("docker client: %w", err)
	}
	return &Client{c: c, PullRetries: 3, PullBackoff: 2 * time.Second}, nil
}

// Close releases the client.
// It first gives running one-shot cleanups a short grace to finish.
func (d *Client) Close() error {
	d.waitReapers(closeGrace)
	d.closed.Store(true)
	return d.c.Close()
}

// Ping reports whether the daemon answers.
func (d *Client) Ping(ctx context.Context) error {
	_, err := d.c.Ping(ctx, client.PingOptions{})
	return err
}

// EnsureNetwork inspects first and creates the network only if it is missing.
func (d *Client) EnsureNetwork(ctx context.Context, n NetworkSpec) (bool, error) {
	name := NetworkName(n.ProjectID)
	subnet, err := ProjectSubnet(n.SubnetIndex)
	if err != nil {
		return false, err
	}
	want := netip.MustParsePrefix(subnet)

	if exists, err := d.checkNetwork(ctx, name, want); err != nil || exists {
		return false, err
	}
	labels := map[string]string{contracts.LabelProject: n.ProjectID}
	for k, v := range n.Labels {
		labels[k] = v
	}
	_, err = d.c.NetworkCreate(ctx, name, client.NetworkCreateOptions{
		Driver: "bridge",
		IPAM:   &network.IPAM{Driver: "default", Config: []network.IPAMConfig{{Subnet: want}}},
		Labels: labels,
	})
	switch {
	case err == nil:
		return true, nil
	case cerrdefs.IsConflict(err) || strings.Contains(err.Error(), "already exists"):
		// Lost a creation race.
		if exists, err2 := d.checkNetwork(ctx, name, want); err2 != nil {
			return false, err2
		} else if exists {
			return false, nil
		}
	}
	return false, fmt.Errorf("create network %s: %w", name, err)
}

// checkNetwork reports whether the network exists, and errors if it exists on
// another subnet (a hand-made or stale network we must not adopt).
func (d *Client) checkNetwork(ctx context.Context, name string, want netip.Prefix) (bool, error) {
	res, err := d.c.NetworkInspect(ctx, name, client.NetworkInspectOptions{})
	if cerrdefs.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("inspect network %s: %w", name, err)
	}
	for _, c := range res.Network.IPAM.Config {
		if c.Subnet == want {
			return true, nil
		}
	}
	return false, fmt.Errorf("network %s exists but not on subnet %s", name, want)
}

// RemoveNetwork removes a network; a missing one is success.
func (d *Client) RemoveNetwork(ctx context.Context, name string) error {
	_, err := d.c.NetworkRemove(ctx, name, client.NetworkRemoveOptions{})
	if err != nil && !cerrdefs.IsNotFound(err) {
		return fmt.Errorf("remove network %s: %w", name, err)
	}
	return nil
}

// ConnectNetwork joins a container to a network. Already connected is success.
func (d *Client) ConnectNetwork(ctx context.Context, containerName, networkName string) error {
	_, err := d.c.NetworkConnect(ctx, networkName, client.NetworkConnectOptions{Container: containerName})
	if err == nil {
		return nil
	}
	if cerrdefs.IsConflict(err) || strings.Contains(err.Error(), "already exists in network") {
		return nil
	}
	return fmt.Errorf("connect %s to %s: %w", containerName, networkName, err)
}

// DisconnectNetwork removes a container from a network. Not connected, or
// either one missing, is success.
func (d *Client) DisconnectNetwork(ctx context.Context, containerName, networkName string) error {
	_, err := d.c.NetworkDisconnect(ctx, networkName, client.NetworkDisconnectOptions{Container: containerName, Force: true})
	if err == nil || cerrdefs.IsNotFound(err) || strings.Contains(err.Error(), "is not connected") {
		return nil
	}
	return fmt.Errorf("disconnect %s from %s: %w", containerName, networkName, err)
}

// PullImage pulls ref. The registry password never reaches an error message.
// A refused connection is retried (the registry may be restarting).
func (d *Client) PullImage(ctx context.Context, ref string, auth PullAuth) error {
	opts := client.ImagePullOptions{}
	if auth.User != "" {
		b, _ := json.Marshal(registry.AuthConfig{Username: auth.User, Password: auth.Password.Value()})
		opts.RegistryAuth = base64.URLEncoding.EncodeToString(b)
	}
	retries, backoff := d.PullRetries, d.PullBackoff
	if retries < 1 {
		retries = 1
	}
	var err error
	for attempt := 1; attempt <= retries; attempt++ {
		err = d.pullOnce(ctx, ref, opts)
		if err == nil {
			return nil
		}
		err = scrub(err, auth.Password.Value())
		if ctx.Err() != nil || attempt == retries || !strings.Contains(err.Error(), "connection refused") {
			break
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("pull %s: %w", ref, ctx.Err())
		case <-time.After(backoff * time.Duration(attempt)):
		}
	}
	return fmt.Errorf("pull %s: %w", ref, err)
}

func (d *Client) pullOnce(ctx context.Context, ref string, opts client.ImagePullOptions) error {
	resp, err := d.c.ImagePull(ctx, ref, opts)
	if err != nil {
		return err
	}
	defer resp.Close()
	return resp.Wait(ctx)
}

// scrub removes a secret from an error's text.
func scrub(err error, secret string) error {
	if err == nil || len(secret) < 4 || !strings.Contains(err.Error(), secret) {
		return err
	}
	return errors.New(strings.ReplaceAll(err.Error(), secret, "[redacted]"))
}

// ImageExists reports whether ref is in the local store (no registry call).
func (d *Client) ImageExists(ctx context.Context, ref string) (bool, error) {
	_, err := d.c.ImageInspect(ctx, ref)
	switch {
	case err == nil:
		return true, nil
	case cerrdefs.IsNotFound(err):
		return false, nil
	}
	return false, fmt.Errorf("inspect image %s: %w", ref, err)
}

// InspectImageUser returns the image's Config.User ("" if unset).
func (d *Client) InspectImageUser(ctx context.Context, ref string) (string, error) {
	res, err := d.c.ImageInspect(ctx, ref)
	if err != nil {
		return "", fmt.Errorf("inspect image %s: %w", ref, err)
	}
	if res.Config == nil {
		return "", nil
	}
	return res.Config.User, nil
}

// accountsFileMax bounds a passwd or group file read from an image.
const accountsFileMax = 1 << 20

// ImageAccounts reads /etc/passwd and /etc/group out of an image without
// running it: a container is created (never started, no network, no command
// that could run) and removed again. Nothing the image holds executes.
func (d *Client) ImageAccounts(ctx context.Context, ref string) ([]byte, []byte, error) {
	res, err := d.c.ContainerCreate(ctx, client.ContainerCreateOptions{
		Config:     &container.Config{Image: ref, Cmd: []string{"/modulo-never-started"}},
		HostConfig: &container.HostConfig{NetworkMode: "none"},
	})
	if err != nil {
		return nil, nil, fmt.Errorf("create reader container for %s: %w", ref, err)
	}
	defer func() { _ = d.Remove(context.WithoutCancel(ctx), res.ID) }()
	passwd, err := d.copyOutFile(ctx, res.ID, "/etc/passwd")
	if err != nil {
		return nil, nil, err
	}
	group, err := d.copyOutFile(ctx, res.ID, "/etc/group")
	if err != nil {
		return nil, nil, err
	}
	return passwd, group, nil
}

// copyOutFile reads one regular file from a container. A missing file is
// (nil, nil). A symlink (docker cp does not follow them) is followed by hand, a
// few hops at most.
func (d *Client) copyOutFile(ctx context.Context, id, path string) ([]byte, error) {
	for hop := 0; hop < 4; hop++ {
		res, err := d.c.CopyFromContainer(ctx, id, client.CopyFromContainerOptions{SourcePath: path})
		if cerrdefs.IsNotFound(err) {
			return nil, nil
		}
		if err != nil {
			return nil, fmt.Errorf("copy %s out of image: %w", path, err)
		}
		hdr, body, err := firstTarEntry(res.Content)
		_ = res.Content.Close()
		if err != nil {
			return nil, fmt.Errorf("read %s from image: %w", path, err)
		}
		if hdr.Typeflag == tar.TypeSymlink {
			path = hdr.Linkname
			if !strings.HasPrefix(path, "/") {
				path = "/etc/" + path
			}
			path = pathpkg.Clean(path)
			continue
		}
		return body, nil
	}
	return nil, fmt.Errorf("%s in the image is a symlink chain that is too long", path)
}

func firstTarEntry(r io.Reader) (*tar.Header, []byte, error) {
	tr := tar.NewReader(r)
	hdr, err := tr.Next()
	if err != nil {
		return nil, nil, err
	}
	if hdr.Typeflag == tar.TypeSymlink {
		return hdr, nil, nil
	}
	b, err := io.ReadAll(io.LimitReader(tr, accountsFileMax+1))
	if err != nil {
		return nil, nil, err
	}
	if len(b) > accountsFileMax {
		return nil, nil, fmt.Errorf("file is larger than %d bytes", accountsFileMax)
	}
	return hdr, b, nil
}

// create builds the Docker request from the spec and creates the container.
// Two things are fixed here, not in the spec: Init is always on, and swap is
// always off (MemorySwap equals Memory). Nothing is published and nothing is
// privileged, whatever the spec says.
func (d *Client) create(ctx context.Context, spec ContainerSpec, autoRemove bool) (string, error) {
	return d.createWith(ctx, spec, autoRemove, false)
}

// createWith is create, plus an open stdin for the one-shot helper (RunOneShot).
func (d *Client) createWith(ctx context.Context, spec ContainerSpec, autoRemove, openStdin bool) (string, error) {
	cfg, hc, nc := CreateRequest(spec, autoRemove, openStdin)
	res, err := d.c.ContainerCreate(ctx, client.ContainerCreateOptions{Name: spec.Name, Config: cfg, HostConfig: hc, NetworkingConfig: nc})
	if err != nil {
		return "", fmt.Errorf("create container %s: %w", spec.Name, err)
	}
	return res.ID, nil
}

// CreateRequest is the whole Docker create request for a spec: the one place a
// ContainerSpec becomes Docker options. It is pure (no daemon), so tests and the
// isolation probe use exactly what the agent sends.
func CreateRequest(spec ContainerSpec, autoRemove, openStdin bool) (*container.Config, *container.HostConfig, *network.NetworkingConfig) {
	pids := spec.PidsLimit
	initOn := true
	hc := &container.HostConfig{
		LogConfig:      container.LogConfig{Type: spec.LogConfig.Type, Config: spec.LogConfig.Config},
		NetworkMode:    container.NetworkMode(spec.Network),
		AutoRemove:     autoRemove,
		CapDrop:        spec.CapDrop,
		CapAdd:         spec.CapAdd,
		Privileged:     false,
		ReadonlyRootfs: spec.ReadOnly,
		Tmpfs:          spec.Tmpfs,
		Init:           &initOn,
		Resources: container.Resources{
			Memory:     spec.Memory,
			MemorySwap: spec.Memory,
			NanoCPUs:   spec.NanoCPUs,
			PidsLimit:  &pids,
			Ulimits:    []*container.Ulimit{{Name: "nofile", Soft: NofileLimit, Hard: NofileLimit}},
		},
	}
	if spec.NoNewPrivileges {
		hc.SecurityOpt = []string{"no-new-privileges:true"}
	}
	if spec.RestartPolicy != "" {
		hc.RestartPolicy = container.RestartPolicy{Name: container.RestartPolicyMode(spec.RestartPolicy)}
	}
	for _, m := range spec.Mounts {
		hc.Mounts = append(hc.Mounts, mountFor(m))
	}
	cfg := &container.Config{
		Image:      spec.Image,
		User:       spec.User,
		Env:        spec.Env,
		Cmd:        spec.Cmd,
		Labels:     spec.Labels,
		Entrypoint: spec.Entrypoint,
	}
	if openStdin {
		cfg.OpenStdin, cfg.StdinOnce, cfg.AttachStdin = true, true, true
		cfg.AttachStdout, cfg.AttachStderr = true, true
	}
	applyDBFields(cfg, hc, spec)
	var nc *network.NetworkingConfig
	if spec.Network != "" && spec.Network != "none" {
		nc = &network.NetworkingConfig{EndpointsConfig: map[string]*network.EndpointSettings{
			spec.Network: {Aliases: spec.Aliases},
		}}
	}
	return cfg, hc, nc
}

// CreateAndStart creates and starts a container. If the start fails, the
// created container is removed again.
func (d *Client) CreateAndStart(ctx context.Context, spec ContainerSpec) (string, error) {
	id, err := d.create(ctx, spec, spec.AutoRemove)
	if err != nil {
		return "", err
	}
	if _, err := d.c.ContainerStart(ctx, id, client.ContainerStartOptions{}); err != nil {
		_ = d.Remove(context.WithoutCancel(ctx), id)
		return "", fmt.Errorf("start container %s: %w", spec.Name, err)
	}
	return id, nil
}

// Stop stops a container, waiting up to timeout before SIGKILL.
func (d *Client) Stop(ctx context.Context, name string, timeout time.Duration) error {
	secs := int(timeout.Seconds())
	_, err := d.c.ContainerStop(ctx, name, client.ContainerStopOptions{Timeout: &secs})
	if err != nil && !cerrdefs.IsNotFound(err) && !cerrdefs.IsNotModified(err) {
		return fmt.Errorf("stop %s: %w", name, err)
	}
	return nil
}

// Remove force-removes a container and its anonymous volumes.
func (d *Client) Remove(ctx context.Context, name string) error {
	_, err := d.c.ContainerRemove(ctx, name, client.ContainerRemoveOptions{Force: true, RemoveVolumes: true})
	if err != nil && !cerrdefs.IsNotFound(err) {
		return fmt.Errorf("remove %s: %w", name, err)
	}
	return nil
}

// InspectState reports a container's state.
func (d *Client) InspectState(ctx context.Context, name string) (ContainerState, error) {
	res, err := d.c.ContainerInspect(ctx, name, client.ContainerInspectOptions{})
	if cerrdefs.IsNotFound(err) {
		return ContainerState{}, nil
	}
	if err != nil {
		return ContainerState{}, fmt.Errorf("inspect %s: %w", name, err)
	}
	st := ContainerState{Exists: true, ID: res.Container.ID}
	if s := res.Container.State; s != nil {
		st.Running, st.Restarting, st.OOMKilled = s.Running, s.Restarting, s.OOMKilled
		st.ExitCode, st.Status = s.ExitCode, string(s.Status)
		st.Health = healthStatus(s)
		st.StartedAt, _ = time.Parse(time.RFC3339Nano, s.StartedAt)
	}
	return st, nil
}

// maxLogBytes caps the output RunProbe and RunOneOff keep.
const maxLogBytes = 64 << 10

// run creates a container, runs it to completion and returns its exit code
// and output. The daemon's AutoRemove is not used: it would delete the
// container before its output could be read, so the container is removed here
// instead (also when ctx is cancelled).
func (d *Client) run(ctx context.Context, spec ContainerSpec) (int, string, error) {
	id, err := d.create(ctx, spec, false)
	if err != nil {
		return 0, "", err
	}
	defer func() { _ = d.Remove(context.WithoutCancel(ctx), id) }()
	if _, err := d.c.ContainerStart(ctx, id, client.ContainerStartOptions{}); err != nil {
		return 0, "", fmt.Errorf("start %s: %w", spec.Name, err)
	}
	w := d.c.ContainerWait(ctx, id, client.ContainerWaitOptions{Condition: container.WaitConditionNotRunning})
	var code int
	select {
	case r := <-w.Result:
		code = int(r.StatusCode)
	case err := <-w.Error:
		return 0, "", fmt.Errorf("wait %s: %w", spec.Name, err)
	case <-ctx.Done():
		return 0, "", ctx.Err()
	}
	logs, err := d.c.ContainerLogs(ctx, id, client.ContainerLogsOptions{ShowStdout: true, ShowStderr: true})
	if err != nil {
		return code, "", nil // output is a courtesy; the exit code is the answer
	}
	defer logs.Close()
	var out limitedBuffer
	_, _ = stdcopy.StdCopy(&out, &out, logs)
	return code, out.String(), nil
}

// RunProbe runs a hardened probe container to completion.
func (d *Client) RunProbe(ctx context.Context, spec ContainerSpec) (int, string, error) {
	return d.run(ctx, spec)
}

// RunOneOff runs a one-off container to completion.
func (d *Client) RunOneOff(ctx context.Context, spec ContainerSpec) (int, string, error) {
	return d.run(ctx, spec)
}

// Logs returns the last tail lines of a container's output (stdout and stderr).
// It is not on the Docker interface; the deploy code asks for it when it can.
func (d *Client) Logs(ctx context.Context, name string, tail int) (string, error) {
	r, err := d.c.ContainerLogs(ctx, name, client.ContainerLogsOptions{ShowStdout: true, ShowStderr: true, Tail: fmt.Sprint(tail)})
	if err != nil {
		if cerrdefs.IsNotFound(err) {
			return "", nil
		}
		return "", fmt.Errorf("logs %s: %w", name, err)
	}
	defer r.Close()
	var out limitedBuffer
	_, _ = stdcopy.StdCopy(&out, &out, r)
	return out.String(), nil
}

// ListByLabel lists containers (running or not) that have all the labels.
func (d *Client) ListByLabel(ctx context.Context, labels map[string]string) ([]ContainerInfo, error) {
	f := client.Filters{}
	for k, v := range labels {
		if v == "" {
			f.Add("label", k)
		} else {
			f.Add("label", k+"="+v)
		}
	}
	res, err := d.c.ContainerList(ctx, client.ContainerListOptions{All: true, Filters: f})
	if err != nil {
		return nil, fmt.Errorf("list containers: %w", err)
	}
	out := make([]ContainerInfo, 0, len(res.Items))
	for _, c := range res.Items {
		ci := ContainerInfo{ID: c.ID, Image: c.Image, Labels: c.Labels, Running: c.State == container.StateRunning}
		if len(c.Names) > 0 {
			ci.Name = strings.TrimPrefix(c.Names[0], "/")
		}
		if c.NetworkSettings != nil {
			for n := range c.NetworkSettings.Networks {
				ci.Networks = append(ci.Networks, n)
			}
		}
		out = append(out, ci)
	}
	return out, nil
}

// RemoveImage removes an image from the local daemon; a missing one is success.
func (d *Client) RemoveImage(ctx context.Context, ref string) error {
	_, err := d.c.ImageRemove(ctx, ref, client.ImageRemoveOptions{})
	if err != nil && !cerrdefs.IsNotFound(err) {
		return fmt.Errorf("remove image %s: %w", ref, err)
	}
	return nil
}

// WatchStarts streams "start" events for one container name.
func (d *Client) WatchStarts(ctx context.Context, name string) (<-chan struct{}, <-chan error) {
	f := client.Filters{}
	f.Add("type", "container")
	f.Add("event", "start")
	f.Add("container", name)
	res := d.c.Events(ctx, client.EventsListOptions{Filters: f})
	starts := make(chan struct{})
	errs := make(chan error, 1)
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case m, ok := <-res.Messages:
				if !ok {
					errs <- errors.New("docker event stream closed")
					return
				}
				// The daemon's name filter matches by prefix/regex, so check the exact name.
				if m.Actor.Attributes["name"] != name {
					continue
				}
				select {
				case starts <- struct{}{}:
				case <-ctx.Done():
					return
				}
			case err, ok := <-res.Err:
				if !ok {
					err = errors.New("docker event stream closed")
				}
				errs <- fmt.Errorf("docker events: %w", err)
				return
			}
		}
	}()
	return starts, errs
}

// StartContainer starts an existing container by name.
func (d *Client) StartContainer(ctx context.Context, name string) error {
	_, err := d.c.ContainerStart(ctx, name, client.ContainerStartOptions{})
	if err != nil && !cerrdefs.IsNotModified(err) {
		return fmt.Errorf("start %s: %w", name, err)
	}
	return nil
}

// StopContainer stops an existing container by name (10 s grace).
func (d *Client) StopContainer(ctx context.Context, name string) error {
	return d.Stop(ctx, name, 10*time.Second)
}

// limitedBuffer keeps the first maxLogBytes written and drops the rest.
type limitedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if room := maxLogBytes - b.buf.Len(); room > 0 {
		b.buf.Write(p[:min(len(p), room)])
	}
	return len(p), nil
}

func (b *limitedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

var _ io.Writer = (*limitedBuffer)(nil)
