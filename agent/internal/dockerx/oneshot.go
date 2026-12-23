package dockerx

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	cerrdefs "github.com/containerd/errdefs"
	"io"
	"strings"
	"time"

	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"
)

// Errors RunOneShot returns for a run the platform cut short. Callers match
// them with errors.Is; none carries any of the run's input or output.
var (
	// ErrOneShotOutputCap means the container wrote more than maxOut bytes to stdout.
	ErrOneShotOutputCap = errors.New("one-shot output cap exceeded")
	// ErrOneShotDeadline means the container was still running at the deadline.
	ErrOneShotDeadline = errors.New("one-shot deadline exceeded")
	// ErrOneShotNotStarted wraps a failure that came before ContainerStart was
	// attempted (create or attach): the container never ran, so nothing it
	// would have done happened.
	ErrOneShotNotStarted = errors.New("one-shot container was not started")
)

// RunOneShot creates a container from spec, attaches stdin, starts it, reads
// stdout until it closes (at most maxOut bytes), and removes the container
// afterwards, whatever happened. At the deadline, when stdout passes maxOut,
// or when ctx ends, the container is killed and the matching error returned
// (ErrOneShotDeadline, ErrOneShotOutputCap, or ctx's error). stderr is read
// and dropped: the helper's own diagnostics are never returned. The container
// is removed without its volumes.
//
// stdin and the spec's env values never appear in an error.
func (d *Client) RunOneShot(ctx context.Context, spec ContainerSpec, stdin []byte, maxOut int64, deadline time.Duration) ([]byte, int, error) {
	if deadline <= 0 {
		return nil, 0, errors.New("one-shot: deadline must be positive")
	}
	rctx, cancel := context.WithTimeout(ctx, deadline)
	defer cancel()

	spec, token := tagOneShot(spec)
	id, err := d.createWith(rctx, spec, false, true)
	if err != nil {
		d.removeAbandonedCreate(ctx, rctx, token, err)
		return nil, 0, d.oneShotErr(ctx, rctx, notStarted(scrubEnv(err, spec.Env)))
	}
	// Removal must outlive a cancelled context; force-remove also kills.
	defer func() {
		bg, stop := context.WithTimeout(context.WithoutCancel(ctx), 20*time.Second)
		defer stop()
		_ = d.RemoveKeepVolumes(bg, id)
	}()

	att, err := d.c.ContainerAttach(rctx, id, client.ContainerAttachOptions{Stream: true, Stdin: true, Stdout: true, Stderr: true})
	if err != nil {
		return nil, 0, d.oneShotErr(ctx, rctx, notStarted(scrubEnv(fmt.Errorf("attach %s: %w", spec.Name, err), spec.Env)))
	}
	defer att.Close()
	// The deadline or a cancel closes the stream, which unblocks the read.
	stopWatch := context.AfterFunc(rctx, att.Close)
	defer stopWatch()

	if _, err := d.c.ContainerStart(rctx, id, client.ContainerStartOptions{}); err != nil {
		return nil, 0, d.oneShotErr(ctx, rctx, scrubEnv(fmt.Errorf("start %s: %w", spec.Name, err), spec.Env))
	}

	stdinDone := make(chan struct{})
	go func() {
		defer close(stdinDone)
		if len(stdin) > 0 {
			_, _ = att.Conn.Write(stdin)
		}
		_ = att.CloseWrite()
	}()
	defer func() {
		att.Close() // a write blocked on a stuck container fails now
		<-stdinDone
	}()

	out := &failingCapWriter{max: maxOut}
	_, copyErr := stdcopy.StdCopy(out, io.Discard, att.Reader)
	switch {
	case out.over:
		return nil, 0, ErrOneShotOutputCap
	case rctx.Err() != nil:
		return nil, 0, d.oneShotErr(ctx, rctx, nil)
	case copyErr != nil:
		return nil, 0, fmt.Errorf("one-shot %s: reading output failed", spec.Name)
	}

	// Stdout is closed; the exit code is the answer, still bounded by the deadline.
	w := d.c.ContainerWait(rctx, id, client.ContainerWaitOptions{Condition: container.WaitConditionNotRunning})
	select {
	case r := <-w.Result:
		return out.buf, int(r.StatusCode), nil
	case err := <-w.Error:
		if rctx.Err() != nil {
			return nil, 0, d.oneShotErr(ctx, rctx, nil)
		}
		return nil, 0, fmt.Errorf("one-shot %s: wait failed: %w", spec.Name, err)
	case <-rctx.Done():
		return nil, 0, d.oneShotErr(ctx, rctx, nil)
	}
}

func notStarted(err error) error {
	return fmt.Errorf("%w: %w", ErrOneShotNotStarted, err)
}

// oneShotErr names why a run ended: the caller's context, the deadline, or
// the given error.
func (d *Client) oneShotErr(parent, run context.Context, err error) error {
	switch {
	case parent.Err() != nil:
		return parent.Err()
	case run.Err() != nil:
		return ErrOneShotDeadline
	}
	return err
}

// failingCapWriter collects stdout and fails the copy as soon as it passes max.
type failingCapWriter struct {
	max  int64
	buf  []byte
	over bool
}

func (w *failingCapWriter) Write(p []byte) (int, error) {
	if int64(len(w.buf))+int64(len(p)) > w.max {
		w.over = true
		return 0, ErrOneShotOutputCap
	}
	w.buf = append(w.buf, p...)
	return len(p), nil
}

// LabelOneShot is put on every one-shot container. Its value is a random token
// that belongs to one call, so the cleanup of an abandoned create finds exactly
// the container that call made and nothing else; a name is never trusted.
const LabelOneShot = "modulo.oneshot"

const (
	// reapWindow bounds the background removal of an abandoned create. A daemon
	// that is slow enough to finish a create after its caller gave up does so well
	// within it; past it the startup sweep (SweepOneShots) is the backstop.
	reapWindow = 45 * time.Second
	// reapInterval is the wait between looks for the container.
	reapInterval = 500 * time.Millisecond
	// closeGrace is how long Close waits for running cleanups.
	closeGrace = 5 * time.Second
)

// tagOneShot returns spec with a fresh per-call identity label (the caller's
// label map is not changed) and the token.
func tagOneShot(spec ContainerSpec) (ContainerSpec, string) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic("one-shot: no randomness: " + err.Error()) // crypto/rand does not fail on supported systems
	}
	token := hex.EncodeToString(b[:])
	labels := make(map[string]string, len(spec.Labels)+1)
	for k, v := range spec.Labels {
		labels[k] = v
	}
	labels[LabelOneShot] = token
	spec.Labels = labels
	return spec, token
}

// removeAbandonedCreate handles a create that the deadline or a cancel cut off
// while the daemon was already making the container: the call fails and the id
// is lost, but the daemon may finish the container later, after any single
// look for it. A name conflict is somebody else's container and is not
// cleaned up. Otherwise a background cleanup, bounded by reapWindow and not
// tied to the caller's cancel, keeps looking for the container that carries
// this call's token and removes it by id. The caller does not wait for it.
func (d *Client) removeAbandonedCreate(ctx, rctx context.Context, token string, createErr error) {
	if token == "" || rctx.Err() == nil || cerrdefs.IsConflict(createErr) || strings.Contains(createErr.Error(), "already exists") {
		return
	}
	d.reapers.Add(1)
	bg, stop := context.WithTimeout(context.WithoutCancel(ctx), d.window())
	go func() {
		defer d.reapers.Done()
		defer stop()
		d.reap(bg, token)
	}()
}

func (d *Client) window() time.Duration {
	if d.reapWindow > 0 {
		return d.reapWindow
	}
	return reapWindow
}

func (d *Client) interval() time.Duration {
	if d.reapInterval > 0 {
		return d.reapInterval
	}
	return reapInterval
}

// reap polls for the container with the token and removes it by id. A create
// makes one container, so it stops after the first one is gone, when ctx ends,
// or when the client is closed.
func (d *Client) reap(ctx context.Context, token string) {
	t := time.NewTicker(d.interval())
	defer t.Stop()
	for {
		if d.closed.Load() {
			return
		}
		found, err := d.ListByLabel(ctx, map[string]string{LabelOneShot: token})
		if err == nil {
			removed := false
			for _, c := range found {
				if c.Labels[LabelOneShot] != token { // belt and braces: never remove what is not ours
					continue
				}
				if d.RemoveKeepVolumes(ctx, c.ID) == nil {
					removed = true
				}
			}
			if removed {
				return
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// SweepOneShots removes every container that carries LabelOneShot. Call it once
// at agent start, before any job runs: a one-shot container left by the last
// process (the agent was stopped while a cleanup was pending, or killed) has no
// owner any more. It returns how many it removed.
func (d *Client) SweepOneShots(ctx context.Context) (int, error) {
	found, err := d.ListByLabel(ctx, map[string]string{LabelOneShot: ""})
	if err != nil {
		return 0, err
	}
	n := 0
	var first error
	for _, c := range found {
		if err := d.RemoveKeepVolumes(ctx, c.ID); err != nil {
			if first == nil {
				first = err
			}
			continue
		}
		n++
	}
	return n, first
}

// waitReapers waits for running cleanups, at most max.
func (d *Client) waitReapers(max time.Duration) bool {
	done := make(chan struct{})
	go func() { d.reapers.Wait(); close(done) }()
	select {
	case <-done:
		return true
	case <-time.After(max):
		return false
	}
}
