package dockerx

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/moby/moby/client"
)

// eventAttrs are the keys Docker adds to an event's attributes besides the
// container's labels; they are not copied into ContainerEvent.Labels.
var eventAttrs = map[string]bool{"name": true, "image": true, "exitCode": true, "signal": true, "execDuration": true}

// WatchContainerEvents streams die, oom and kill events of containers that have
// every label in labels (value "" = the key alone). One stream, filtered by the
// daemon: the agent does not read every event of the host. A failed or closed
// stream sends one error and closes the first channel; the caller subscribes
// again with a back-off. Events carry the exit code (die) and signal (kill).
func (d *Client) WatchContainerEvents(ctx context.Context, labels map[string]string) (<-chan ContainerEvent, <-chan error) {
	f := client.Filters{}
	f.Add("type", "container")
	for _, a := range []string{"die", "oom", "kill"} {
		f.Add("event", a)
	}
	for k, v := range labels {
		if v == "" {
			f.Add("label", k)
		} else {
			f.Add("label", k+"="+v)
		}
	}
	res := d.c.Events(ctx, client.EventsListOptions{Filters: f})
	out := make(chan ContainerEvent)
	errs := make(chan error, 1)
	go func() {
		defer close(out)
		for {
			select {
			case <-ctx.Done():
				return
			case m, ok := <-res.Messages:
				if !ok {
					errs <- errors.New("docker event stream closed")
					return
				}
				ev := ContainerEvent{
					Action: string(m.Action), ID: m.Actor.ID, Name: m.Actor.Attributes["name"],
					Signal: m.Actor.Attributes["signal"], Labels: map[string]string{},
				}
				for k, v := range m.Actor.Attributes {
					if !eventAttrs[k] {
						ev.Labels[k] = v
					}
				}
				if s, ok := m.Actor.Attributes["exitCode"]; ok {
					if n, err := strconv.Atoi(s); err == nil {
						ev.ExitCode = &n
					}
				}
				if m.TimeNano > 0 {
					ev.Time = time.Unix(0, m.TimeNano).UTC()
				} else {
					ev.Time = time.Unix(m.Time, 0).UTC()
				}
				select {
				case out <- ev:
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
	return out, errs
}

// InspectRestart reads what a crash record needs, at once after a die event
// (the restart policy overwrites it on the next run). A missing container is
// not an error: Exists is false.
func (d *Client) InspectRestart(ctx context.Context, name string) (RestartInfo, error) {
	res, err := d.c.ContainerInspect(ctx, name, client.ContainerInspectOptions{})
	if cerrdefs.IsNotFound(err) {
		return RestartInfo{}, nil
	}
	if err != nil {
		return RestartInfo{}, fmt.Errorf("inspect %s: %w", name, err)
	}
	ri := RestartInfo{Exists: true, RestartCount: res.Container.RestartCount}
	if s := res.Container.State; s != nil {
		ri.Running, ri.Restarting, ri.OOMKilled, ri.ExitCode = s.Running, s.Restarting, s.OOMKilled, s.ExitCode
		ri.StartedAt, _ = time.Parse(time.RFC3339Nano, s.StartedAt)
		ri.FinishedAt, _ = time.Parse(time.RFC3339Nano, s.FinishedAt)
	}
	return ri, nil
}

// InspectEnv reads what a container runs with: its Config.Env without the
// entries the image sets itself (the same KEY=value). That leaves what Modulo
// injected (the app's env, database URLs, PORT) and what was set at create time.
// A missing container is not an error. Errors carry no value.
func (d *Client) InspectEnv(ctx context.Context, name string) (ContainerEnv, error) {
	res, err := d.c.ContainerInspect(ctx, name, client.ContainerInspectOptions{})
	if cerrdefs.IsNotFound(err) {
		return ContainerEnv{}, nil
	}
	if err != nil {
		return ContainerEnv{}, fmt.Errorf("inspect %s: %w", name, err)
	}
	out := ContainerEnv{Exists: true}
	if res.Container.Config == nil {
		return out, nil
	}
	imageEnv := map[string]bool{}
	if img := res.Container.Image; img != "" {
		ir, err := d.c.ImageInspect(ctx, img)
		switch {
		case err == nil:
			if ir.Config != nil {
				for _, e := range ir.Config.Env {
					imageEnv[e] = true
				}
			}
		case cerrdefs.IsNotFound(err):
			// The image is gone: every variable counts as the container's own.
		default:
			return ContainerEnv{}, fmt.Errorf("inspect image of %s: %w", name, err)
		}
	}
	for _, e := range res.Container.Config.Env {
		if imageEnv[e] {
			continue
		}
		k, v, ok := strings.Cut(e, "=")
		if !ok || v == "" {
			continue
		}
		out.Env = append(out.Env, EnvVar{Key: k, Value: v})
	}
	return out, nil
}
