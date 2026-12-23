package deploy

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/ashis05/modulo/agent/internal/dockerx"
)

// appLogTail is how many lines of the app's own output a failure shows.
const appLogTail = 20

type probeResult struct {
	code int
	logs string
	err  error
}

// healthCheck runs the one probe container for this deployment (a separate container,
// because the agent is not on project networks) and watches the app container while
// it runs. nil means healthy; a *deployFailure means the old version stays.
func (r *run) healthCheck(ctx context.Context, container string) error {
	rt, d, sink := r.rt, r.d, r.sink
	spec, err := ProbeSpec(d, container)
	if err != nil {
		return failf("%s", err.Error())
	}
	if p := dockerx.HardeningProblems(spec, false); len(p) > 0 {
		return failf("Internal error: the health check container was not hardened (%s)", strings.Join(p, "; "))
	}
	if _, err := rt.p.Docker.InspectImageUser(ctx, ProbeImage); err != nil {
		// Not on this machine yet: pull it once (Docker Hub, no login) and keep it.
		if err := rt.p.Docker.PullImage(ctx, ProbeImage, dockerx.PullAuth{}); err != nil {
			return fmt.Errorf("pull the health check image: %w", err)
		}
	}
	if err := rt.p.Docker.Remove(ctx, spec.Name); err != nil { // a leftover from a crashed attempt
		return err
	}

	timeout := int(d.HealthTimeoutSeconds)
	what := fmt.Sprintf("TCP connect to port %d", d.Port)
	if d.HealthPath.Valid && d.HealthPath.String != "" {
		what = fmt.Sprintf("GET %s on port %d", d.HealthPath.String, d.Port)
	}
	sink.Writef("==> Health check: %s, up to %d seconds, 2 successes in a row", what, timeout)

	pctx, cancel := context.WithCancel(ctx)
	defer cancel()
	res := make(chan probeResult, 1)
	go func() {
		code, logs, err := rt.p.Docker.RunProbe(pctx, spec)
		res <- probeResult{code: code, logs: logs, err: err}
	}()
	// Whatever happens, the probe container does not outlive this call.
	defer func() {
		cancel()
		bg, c := r.bg(ctx)
		defer c()
		_ = rt.p.Docker.Remove(bg, spec.Name)
	}()

	tick := time.NewTicker(rt.p.StatePoll)
	defer tick.Stop()
	for {
		select {
		case pr := <-res:
			r.writeProbeLog(pr.logs)
			switch {
			case ctx.Err() != nil:
				return ctx.Err()
			case pr.err != nil:
				return fmt.Errorf("run the health check: %w", pr.err)
			case pr.code == 0:
				sink.Write("Healthy")
				return nil
			}
			// The probe gave up. Say why, with the app's own output if it is gone.
			msg := fmt.Sprintf("The app did not pass the health check within %d seconds (%s)", timeout, what)
			if st, err := rt.p.Docker.InspectState(ctx, container); err == nil && stopped(st) {
				msg = r.exitMessage(st)
			}
			return failf("%s", msg+r.appOutput(ctx, container))
		case <-tick.C:
			st, err := rt.p.Docker.InspectState(ctx, container)
			if err != nil || !stopped(st) {
				continue // a flaky inspect is not a failed app
			}
			// The app exited or is restart-looping: stop waiting for the probe.
			cancel()
			select { // the probe's own output, if it is already in
			case pr := <-res:
				r.writeProbeLog(pr.logs)
			default:
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return failf("%s", r.exitMessage(st)+r.appOutput(ctx, container))
		case <-ctx.Done():
			return ctx.Err() // the deferred cleanup cancels and removes the probe
		}
	}
}

// stopped reports whether the app container is gone, exited or restart-looping.
func stopped(st dockerx.ContainerState) bool { return !st.Exists || !st.Running || st.Restarting }

func (r *run) exitMessage(st dockerx.ContainerState) string {
	switch {
	case !st.Exists:
		return "The app container disappeared before it became healthy"
	case st.OOMKilled:
		return fmt.Sprintf("The app ran out of memory (limit %d MB) before it became healthy", r.d.MemoryMb)
	case st.Restarting:
		return fmt.Sprintf("The app keeps crashing and restarting (last exit code %d)", st.ExitCode)
	default:
		return fmt.Sprintf("The app stopped with exit code %d before it became healthy", st.ExitCode)
	}
}

func (r *run) writeProbeLog(logs string) {
	for _, l := range strings.Split(strings.TrimRight(logs, "\n"), "\n") {
		if strings.TrimSpace(l) != "" {
			r.sink.Write("  probe: " + l)
		}
	}
}

// appOutput writes the app's last lines into the deploy log (through the
// sink's redaction) and returns a hint for the failure text when the app was
// stopped by the read-only filesystem.
func (r *run) appOutput(ctx context.Context, container string) string {
	t, ok := r.rt.p.Docker.(LogTailer)
	if !ok {
		return ""
	}
	bg, cancel := r.bg(ctx)
	defer cancel()
	out, err := t.Logs(bg, container, appLogTail)
	if err != nil || strings.TrimSpace(out) == "" {
		return ""
	}
	r.sink.Writef("App output (last %d lines):", appLogTail)
	for _, l := range strings.Split(strings.TrimRight(out, "\n"), "\n") {
		r.sink.Write("  | " + l)
	}
	if strings.Contains(strings.ToLower(out), "read-only file system") {
		return ". The app tried to write to a read-only filesystem: turn off the read-only filesystem option in the app settings if it needs to write files"
	}
	return ""
}
