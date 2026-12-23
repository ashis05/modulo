//go:build integration

package deploy

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/ashis05/modulo/agent/internal/imgcheck"
)

type fakeImages struct {
	mu   sync.Mutex
	err  error
	refs []string
	// after is the digest the tag has after the pull ("" = unchanged).
	after string
}

func (f *fakeImages) Check(_ context.Context, ref string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.refs = append(f.refs, ref)
	return "sha256:checked", f.err
}

func (f *fakeImages) Digest(context.Context, string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.after != "" {
		return f.after, nil
	}
	return "sha256:checked", nil
}

// The tag moved between the check and the pull: nothing is created, the job
// errors and is retried.
func TestTagChangedAfterPullCreatesNoContainer(t *testing.T) {
	e := setup(t)
	e.images.after = "sha256:other"
	id := e.deployment(t)
	if err := e.run(id); err == nil || !strings.Contains(err.Error(), "tag changed") {
		t.Fatalf("want a retryable error, got %v", err)
	}
	if len(e.docker.Specs) != 0 {
		t.Fatal("a container was created from a swapped tag")
	}
}

// A new build, a redeploy and a rollback are all deploy jobs on a stored image
// ref, so one check before the pull covers them. An image over the limit fails
// the deployment with a plain message, and nothing is pulled or created.
func TestOversizedImageFailsBeforePullAndCreate(t *testing.T) {
	e := setup(t)
	e.images.err = &imgcheck.TooLargeError{Size: 64 << 20}
	id := e.deployment(t)
	if err := e.run(id); err != nil {
		t.Fatalf("a refused image is a handled failure, got %v", err)
	}
	st, msg := e.status(t, id)
	if st != "failed" || !strings.Contains(msg, "too large") {
		t.Fatalf("status %s %q", st, msg)
	}
	if n := len(e.docker.CallsTo("PullImage")); n != 0 {
		t.Fatalf("PullImage called %d times", n)
	}
	if len(e.docker.Specs) != 0 {
		t.Fatalf("a container was created: %d specs", len(e.docker.Specs))
	}
	if !strings.Contains(e.logLines(t, id), "too large") {
		t.Fatalf("log does not tell the user:\n%s", e.logLines(t, id))
	}
}

func TestUndeterminedSizeFailsClosed(t *testing.T) {
	e := setup(t)
	e.images.err = &imgcheck.UndeterminedError{Why: "the manifest is not valid JSON"}
	id := e.deployment(t)
	if err := e.run(id); err != nil {
		t.Fatal(err)
	}
	if st, msg := e.status(t, id); st != "failed" || !strings.Contains(msg, "could not check") {
		t.Fatalf("status %s %q", st, msg)
	}
	if len(e.docker.CallsTo("PullImage")) != 0 || len(e.docker.Specs) != 0 {
		t.Fatal("the image was used")
	}
}

// A registry that cannot be reached is not a verdict on the image: the job
// errors (and is retried), the image is not run.
func TestRegistryErrorRetriesAndDoesNotRun(t *testing.T) {
	e := setup(t)
	e.images.err = errors.New("registry answered HTTP 503 for the manifest")
	id := e.deployment(t)
	if err := e.run(id); err == nil {
		t.Fatal("want an error so the queue retries")
	}
	if len(e.docker.CallsTo("PullImage")) != 0 || len(e.docker.Specs) != 0 {
		t.Fatal("the image was used")
	}
}

func TestMissingImageKeepsTheOldMessage(t *testing.T) {
	e := setup(t)
	e.images.err = imgcheck.ErrNotInRegistry
	id := e.deployment(t)
	if err := e.run(id); err != nil {
		t.Fatal(err)
	}
	if _, msg := e.status(t, id); !strings.Contains(msg, "no longer in the registry") {
		t.Fatalf("msg %q", msg)
	}
}
