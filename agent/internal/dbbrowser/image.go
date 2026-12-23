package dbbrowser

import (
	"context"
	"strings"
	"sync"
	"time"

	"github.com/ashis05/modulo/agent/internal/deps"
	"github.com/ashis05/modulo/agent/internal/dockerx"
)

// pullTimeout bounds one pull of the helper image. It is its own budget, apart
// from the helper's deadline, and it fits inside the panel's result key (3 min
// from the request) with room for the helper's own run (35 s at most).
const pullTimeout = 90 * time.Second

// pullCall is the pull in progress; every request that needs the image waits on it.
type pullCall struct {
	ref  string
	done chan struct{}
	err  error
}

var (
	pullMu  sync.Mutex
	pullCur *pullCall
)

// ensureImage makes sure ref is in the local store. It asks the local store
// first, so the normal path never contacts the registry. A missing image is
// pulled once for all callers; the pull runs on its own bounded context, so a
// caller's cancel ends that caller's wait and not the pull.
func ensureImage(ctx context.Context, dk dockerx.Docker, ref string) error {
	// An inspect error other than "not found" is treated as missing: a pull
	// either fixes it or fails with the reason.
	if ok, err := dk.ImageExists(ctx, ref); err == nil && ok {
		return nil
	}
	pullMu.Lock()
	c := pullCur
	if c == nil || c.ref != ref {
		c = &pullCall{ref: ref, done: make(chan struct{})}
		pullCur = c
		go func() {
			pctx, cancel := context.WithTimeout(context.Background(), pullTimeout)
			defer cancel()
			c.err = dk.PullImage(pctx, ref, dockerx.PullAuth{})
			pullMu.Lock()
			if pullCur == c {
				pullCur = nil
			}
			pullMu.Unlock()
			close(c.done)
		}()
	}
	pullMu.Unlock()
	select {
	case <-c.done:
		return c.err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// EnsureImage pulls the helper image at agent startup when it is missing. It
// is meant for a goroutine: it never blocks or fails startup, it only logs.
func EnsureImage(ctx context.Context, d deps.Deps) {
	if d.Config.DBQImage == "" || d.Docker == nil {
		return
	}
	if err := ensureImage(ctx, d.Docker, d.Config.DBQImage); err != nil {
		if ctx.Err() == nil {
			reason := reasonOf(err, "")
			d.Log.Warn("database browser helper image is missing and the pull failed: pull it on the server (docker compose pull)", "reason", reason)
		}
		return
	}
	d.Log.Info("database browser helper image is ready")
}

// reasonOf is the text of an error from Docker (inspect, pull, create, attach,
// start), for the log. dockerx never puts a run's stdin, SQL or output in these
// errors (the password travels on stdin, not in env); the password is cut out
// anyway and the length is capped. Only call it with errors that came from Docker.
func reasonOf(err error, secret string) string {
	s := err.Error()
	if len(secret) >= 4 {
		s = strings.ReplaceAll(s, secret, "[redacted]")
	}
	if len(s) > 300 {
		s = s[:300] + "..."
	}
	return s
}
