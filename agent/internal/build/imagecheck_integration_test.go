//go:build integration

package build

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/ashis05/modulo/agent/internal/imgcheck"
	"github.com/ashis05/modulo/agent/internal/testdb"
)

// An image whose config is over the limit fails the build, so no deployment
// is made; a registry that cannot answer errors so the job is retried.
func TestOversizedImageFailsTheBuild(t *testing.T) {
	var checked string
	e := setup(t, time.Minute, func(context.Context, SolveParams) error { return nil })
	e.h.h.CheckImage = func(_ context.Context, ref string) error {
		checked = ref
		return &imgcheck.TooLargeError{Size: 64 << 20}
	}
	if err := e.h.run(context.Background(), e.job); err != nil {
		t.Fatalf("a refused image is a handled result, got %v", err)
	}
	status, _, image, errMsg, _ := e.row(t)
	if status != "failed" || image != "" || !strings.Contains(errMsg, "too large") {
		t.Fatalf("row = %s %q %q", status, image, errMsg)
	}
	if checked != "registry:5000/proj/web:"+testSha {
		t.Fatalf("checked %q", checked)
	}
	if n := testdb.Count(t, e.pool, `SELECT 1 FROM deployments`); n != 0 {
		t.Fatalf("deployments = %d", n)
	}
}

func TestImageCheckRegistryErrorRetriesTheBuild(t *testing.T) {
	e := setup(t, time.Minute, func(context.Context, SolveParams) error { return nil })
	e.h.h.CheckImage = func(context.Context, string) error { return errors.New("registry answered HTTP 503 for the manifest") }
	if err := e.h.run(context.Background(), e.job); err == nil {
		t.Fatal("want an error so the queue retries")
	}
	if n := testdb.Count(t, e.pool, `SELECT 1 FROM deployments`); n != 0 {
		t.Fatalf("deployments = %d", n)
	}
}
