package dockerx

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"
)

// ErrOneShotWrite means the writer given to RunOneShotStream failed (for a
// backup: the upload broke). The container is killed and removed. The writer's
// own error is wrapped, so a caller can still match it with errors.Is.
var ErrOneShotWrite = errors.New("one-shot output write failed")

// stdinGrace is how long the run waits for a stdin reader that does not return
// after the container is gone. The reader must give up when ctx ends (a body
// from an HTTP client does); this only stops a bad one from hanging the agent.
const stdinGrace = 3 * time.Second

// RunOneShotStream is RunOneShot for output that must not be held in memory: a
// database dump, a restore. The container's stdout is copied to stdout as it
// arrives, and stdin (which may be a stream, not a buffer) is copied in, then
// closed so the process sees end of input. The container is killed and removed
// at the deadline, when ctx ends, when stdout's Write fails, and when the
// process exits. stderr is read and dropped (a dump's diagnostics can hold table
// names). The exit code is returned when the container ran to the end.
//
// stdin (and the spec's env) never appear in an error. Errors: ErrOneShotDeadline,
// ctx's own error, ErrOneShotNotStarted (nothing ran), ErrOneShotWrite (wrapping
// the writer's error). stdin may be nil.
func (d *Client) RunOneShotStream(ctx context.Context, spec ContainerSpec, stdin io.Reader, stdout io.Writer, deadline time.Duration) (int, error) {
	return d.runOneShotStream(ctx, spec, stdin, stdout, io.Discard, deadline)
}

// RunOneShotStreamBoth is RunOneShotStream with stderr copied to its own writer
// instead of dropped. A write error on either writer kills the container
// (ErrOneShotWrite). Used by the release command, whose tools report errors on
// stderr. The two writers are fed from one goroutine, never concurrently.
func (d *Client) RunOneShotStreamBoth(ctx context.Context, spec ContainerSpec, stdin io.Reader, stdout, stderr io.Writer, deadline time.Duration) (int, error) {
	return d.runOneShotStream(ctx, spec, stdin, stdout, stderr, deadline)
}

func (d *Client) runOneShotStream(ctx context.Context, spec ContainerSpec, stdin io.Reader, stdout, stderr io.Writer, deadline time.Duration) (int, error) {
	if deadline <= 0 {
		return 0, errors.New("one-shot: deadline must be positive")
	}
	rctx, cancel := context.WithTimeout(ctx, deadline)
	defer cancel()

	spec, token := tagOneShot(spec)
	id, err := d.createWith(rctx, spec, false, true)
	if err != nil {
		d.removeAbandonedCreate(ctx, rctx, token, err)
		return 0, d.oneShotErr(ctx, rctx, notStarted(scrubEnv(err, spec.Env)))
	}
	defer func() {
		bg, stop := context.WithTimeout(context.WithoutCancel(ctx), 20*time.Second)
		defer stop()
		_ = d.RemoveKeepVolumes(bg, id)
	}()

	att, err := d.c.ContainerAttach(rctx, id, client.ContainerAttachOptions{Stream: true, Stdin: true, Stdout: true, Stderr: true})
	if err != nil {
		return 0, d.oneShotErr(ctx, rctx, notStarted(scrubEnv(fmt.Errorf("attach %s: %w", spec.Name, err), spec.Env)))
	}
	defer att.Close()
	stopWatch := context.AfterFunc(rctx, att.Close)
	defer stopWatch()

	if _, err := d.c.ContainerStart(rctx, id, client.ContainerStartOptions{}); err != nil {
		return 0, d.oneShotErr(ctx, rctx, scrubEnv(fmt.Errorf("start %s: %w", spec.Name, err), spec.Env))
	}

	stdinDone := make(chan struct{})
	go func() {
		defer close(stdinDone)
		if stdin != nil {
			// A copy error means the container closed its stdin (a process that
			// does not read it) or the reader failed: either way the exit code
			// and stdout say what happened.
			_, _ = io.Copy(att.Conn, stdin)
		}
		_ = att.CloseWrite()
	}()
	defer func() {
		att.Close()
		select {
		case <-stdinDone:
		case <-time.After(stdinGrace):
		}
	}()

	w := &trackWriter{w: stdout}
	ew := &trackWriter{w: stderr}
	_, copyErr := stdcopy.StdCopy(w, ew, att.Reader)
	switch {
	case w.err != nil:
		return 0, fmt.Errorf("one-shot %s: %w: %w", spec.Name, ErrOneShotWrite, w.err)
	case ew.err != nil:
		return 0, fmt.Errorf("one-shot %s: %w: %w", spec.Name, ErrOneShotWrite, ew.err)
	case rctx.Err() != nil:
		return 0, d.oneShotErr(ctx, rctx, nil)
	case copyErr != nil:
		return 0, fmt.Errorf("one-shot %s: reading output failed", spec.Name)
	}

	wt := d.c.ContainerWait(rctx, id, client.ContainerWaitOptions{Condition: container.WaitConditionNotRunning})
	select {
	case r := <-wt.Result:
		return int(r.StatusCode), nil
	case err := <-wt.Error:
		if rctx.Err() != nil {
			return 0, d.oneShotErr(ctx, rctx, nil)
		}
		return 0, fmt.Errorf("one-shot %s: wait failed: %w", spec.Name, err)
	case <-rctx.Done():
		return 0, d.oneShotErr(ctx, rctx, nil)
	}
}

// trackWriter passes writes through and remembers the first failure, so the
// caller can tell a broken writer from a broken stream.
type trackWriter struct {
	w   io.Writer
	err error
}

func (t *trackWriter) Write(p []byte) (int, error) {
	n, err := t.w.Write(p)
	if err != nil && t.err == nil {
		t.err = err
	}
	return n, err
}
