package dockerx

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	cerrdefs "github.com/containerd/errdefs"
	"io"
	"strings"
	"time"

	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/client"
)

// RemoveKeepVolumes force-removes a container without removing its volumes
// (named or anonymous). Missing is success. Database code uses this instead of
// Remove, which also deletes anonymous volumes.
func (d *Client) RemoveKeepVolumes(ctx context.Context, name string) error {
	_, err := d.c.ContainerRemove(ctx, name, client.ContainerRemoveOptions{Force: true, RemoveVolumes: false})
	if err != nil && !cerrdefs.IsNotFound(err) {
		return fmt.Errorf("remove %s: %w", name, err)
	}
	return nil
}

// Exec runs cmd in a running container. stdin (may be nil) is sent and then
// closed; env is KEY=value for this exec only. stdout and stderr are returned
// together, truncated at maxOut bytes (the rest is read and dropped so the
// process never blocks on a full pipe).
//
// The context is the deadline: when it ends the stream is closed and Exec
// returns the context's error. Docker cannot signal an exec'd process, so a
// process that ignores a closed stdin and output keeps running inside the
// container until it exits on its own; callers bound the work (for example a
// SQL statement timeout) and a database restart clears it.
//
// Nothing read from stdin and no env value appears in an error.
func (d *Client) Exec(ctx context.Context, name string, cmd []string, stdin io.Reader, env []string, maxOut int64) (int, string, error) {
	if len(cmd) == 0 {
		return 0, "", errors.New("exec: empty command")
	}
	created, err := d.c.ExecCreate(ctx, name, client.ExecCreateOptions{
		AttachStdin: stdin != nil, AttachStdout: true, AttachStderr: true,
		Env: env, Cmd: cmd,
	})
	if err != nil {
		return 0, "", scrubEnv(fmt.Errorf("exec in %s: %w", name, err), env)
	}
	att, err := d.c.ExecAttach(ctx, created.ID, client.ExecAttachOptions{})
	if err != nil {
		return 0, "", scrubEnv(fmt.Errorf("exec attach in %s: %w", name, err), env)
	}
	defer att.Close()
	// The deadline or a cancel closes the connection, which unblocks the read
	// and the stdin write below.
	stopWatch := context.AfterFunc(ctx, att.Close)
	defer stopWatch()

	var stdinDone chan struct{}
	if stdin != nil {
		stdinDone = make(chan struct{})
		go func() {
			defer close(stdinDone)
			_, _ = io.Copy(att.Conn, stdin)
			_ = att.CloseWrite()
		}()
	}

	out := &capWriter{max: maxOut}
	_, copyErr := stdcopy.StdCopy(out, out, att.Reader)
	if ctx.Err() != nil {
		return 0, "", fmt.Errorf("exec in %s: %w", name, ctx.Err())
	}
	if copyErr != nil {
		return 0, "", errors.New("exec in " + name + ": reading output failed")
	}
	if stdinDone != nil {
		// The process closed its output; the copy ends once the connection
		// closes (deferred), unless the caller's reader blocks, so wait only a
		// moment for it.
		att.Close()
		select {
		case <-stdinDone:
		case <-time.After(time.Second):
		}
	}
	code, err := d.execExit(ctx, created.ID)
	if err != nil {
		return 0, out.String(), fmt.Errorf("exec in %s: %w", name, err)
	}
	return code, out.String(), nil
}

// ExecStream runs cmd in a running container and copies its stdout to out as it
// arrives (stderr is read and dropped: it can carry anything and is never logged
// or returned). It has no stdin. env is KEY=value for this exec only. It returns
// the exit code; a write error on out (the consumer is gone) or the context
// ending closes the stream and is returned as an error. Docker cannot signal an
// exec'd process, so on cancel the process ends when it next writes to the
// closed stream. Nothing from the command or env appears in an error.
func (d *Client) ExecStream(ctx context.Context, name string, cmd []string, env []string, out io.Writer) (int, error) {
	if len(cmd) == 0 {
		return 0, errors.New("exec: empty command")
	}
	created, err := d.c.ExecCreate(ctx, name, client.ExecCreateOptions{
		AttachStdout: true, AttachStderr: true, Env: env, Cmd: cmd,
	})
	if err != nil {
		return 0, scrubEnv(fmt.Errorf("exec in %s: %w", name, err), env)
	}
	att, err := d.c.ExecAttach(ctx, created.ID, client.ExecAttachOptions{})
	if err != nil {
		return 0, scrubEnv(fmt.Errorf("exec attach in %s: %w", name, err), env)
	}
	defer att.Close()
	stopWatch := context.AfterFunc(ctx, att.Close)
	defer stopWatch()

	w := &sinkErrWriter{w: out}
	_, copyErr := stdcopy.StdCopy(w, io.Discard, att.Reader)
	if ctx.Err() != nil {
		return 0, fmt.Errorf("exec in %s: %w", name, ctx.Err())
	}
	if w.err != nil {
		return 0, ErrExecSink
	}
	if copyErr != nil {
		return 0, errors.New("exec in " + name + ": reading output failed")
	}
	code, err := d.execExit(ctx, created.ID)
	if err != nil {
		return 0, fmt.Errorf("exec in %s: %w", name, err)
	}
	return code, nil
}

// ErrExecSink means the writer given to ExecStream failed, so the command's
// output was not delivered (for example the bucket refused the upload).
var ErrExecSink = errors.New("exec stream: the output writer failed")

// sinkErrWriter remembers the first write error so ExecStream can tell a failing
// consumer from a failing command.
type sinkErrWriter struct {
	w   io.Writer
	err error
}

func (e *sinkErrWriter) Write(p []byte) (int, error) {
	n, err := e.w.Write(p)
	if err != nil && e.err == nil {
		e.err = err
	}
	return n, err
}

// execExit waits until the exec has stopped and returns its exit code.
func (d *Client) execExit(ctx context.Context, id string) (int, error) {
	for {
		res, err := d.c.ExecInspect(ctx, id, client.ExecInspectOptions{})
		if err != nil {
			return 0, fmt.Errorf("inspect exec: %w", err)
		}
		if !res.Running {
			return res.ExitCode, nil
		}
		select {
		case <-ctx.Done():
			return 0, ctx.Err()
		case <-time.After(20 * time.Millisecond):
		}
	}
}

// capWriter keeps the first max bytes and silently drops the rest.
type capWriter struct {
	max int64
	buf bytes.Buffer
}

func (w *capWriter) Write(p []byte) (int, error) {
	if room := w.max - int64(w.buf.Len()); room > 0 {
		w.buf.Write(p[:min(int64(len(p)), room)])
	}
	return len(p), nil
}

func (w *capWriter) String() string { return w.buf.String() }

// scrubEnv removes every env value from an error's text (a daemon error could
// echo part of the request).
func scrubEnv(err error, env []string) error {
	if err == nil {
		return nil
	}
	msg := err.Error()
	changed := false
	for _, kv := range env {
		if _, v, ok := strings.Cut(kv, "="); ok && len(v) >= 4 && strings.Contains(msg, v) {
			msg = strings.ReplaceAll(msg, v, "[redacted]")
			changed = true
		}
	}
	if !changed {
		return err
	}
	return errors.New(msg)
}
