package build

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ashis05/modulo/agent/internal/imgcheck"
	"github.com/ashis05/modulo/agent/internal/logsink"
	"github.com/ashis05/modulo/contracts"
	"github.com/google/uuid"
	bkclient "github.com/moby/buildkit/client"
)

type memLogStore struct {
	mu    sync.Mutex
	lines []string
}

func (m *memLogStore) WriteBatch(_ context.Context, _ uuid.UUID, l []logsink.Line) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, x := range l {
		m.lines = append(m.lines, x.Text)
	}
	return nil
}
func (m *memLogStore) Notify(context.Context, uuid.UUID) error { return nil }

// TestRealBuildKitAndRegistryImageConfigCheck builds real images with a real
// buildkitd, pushes them to a real registry and runs the image check on them. It
// only runs when MODULO_REAL_BUILDKIT (e.g. tcp://127.0.0.1:55002), MODULO_REAL_REGISTRY_PUSH
// (the registry as buildkitd reaches it, e.g. reg:5000) and MODULO_REAL_REGISTRY_URL (the
// registry as this test reaches it, e.g. http://127.0.0.1:55001) are set.
func TestRealBuildKitAndRegistryImageConfigCheck(t *testing.T) {
	addr, push, base := os.Getenv("MODULO_REAL_BUILDKIT"), os.Getenv("MODULO_REAL_REGISTRY_PUSH"), os.Getenv("MODULO_REAL_REGISTRY_URL")
	if addr == "" || push == "" || base == "" {
		t.Skip("set MODULO_REAL_BUILDKIT, MODULO_REAL_REGISTRY_PUSH and MODULO_REAL_REGISTRY_URL to run against real daemons")
	}
	chk := &imgcheck.Checker{Base: base, Hosts: []string{push}}

	solve := func(name, dockerfile string) string {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "Dockerfile"), []byte(dockerfile), 0o644); err != nil {
			t.Fatal(err)
		}
		store := &memLogStore{}
		sink := logsink.New(store, uuid.New(), logsink.Options{})
		ref := fmt.Sprintf("%s/proj/%s:v1", push, name)
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
		defer cancel()
		err := Solve(ctx, SolveParams{
			Addr: addr, Mode: contracts.BuildModeDockerfile, ContextDir: dir, PushRef: ref, RegistryHost: push, Sink: sink,
		})
		_ = sink.Close()
		if err != nil {
			t.Fatalf("solve %s: %v", name, err)
		}
		return ref
	}

	small := solve("small", "FROM scratch\nENV A=1\nLABEL x=y\n")
	if err := chk.CheckOnly(context.Background(), small); err != nil {
		t.Fatalf("a normal image must pass: %v", err)
	}

	// A push with provenance and SBOM attestations is an index with attestation
	// manifests next to the image: it must still pass.
	{
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "Dockerfile"), []byte("FROM scratch\nENV A=1\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		ref := push + "/proj/attested:v1"
		opt, err := SolveOpt(SolveParams{Addr: addr, Mode: contracts.BuildModeDockerfile, ContextDir: dir, PushRef: ref, RegistryHost: push})
		if err != nil {
			t.Fatal(err)
		}
		opt.FrontendAttrs["attest:provenance"] = "mode=max"
		opt.FrontendAttrs["attest:sbom"] = ""
		c, err := bkclient.New(context.Background(), addr)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		if _, err := c.Solve(context.Background(), nil, opt, nil); err != nil {
			t.Fatalf("attested solve: %v", err)
		}
		d, err := chk.Check(context.Background(), ref)
		if err != nil {
			t.Fatalf("an image with attestations must pass: %v", err)
		}
		t.Logf("attested index digest %s", d)
	}

	// 1 byte doubled 21 times is 2 MiB; labels carry it into the image config.
	var b strings.Builder
	b.WriteString("FROM scratch\nENV E0=x\n")
	for i := 1; i <= 21; i++ {
		fmt.Fprintf(&b, "ENV E%d=$E%d$E%d\n", i, i-1, i-1)
	}
	b.WriteString("LABEL big=$E21\n")
	bomb := solve("bomb", b.String())
	err := chk.CheckOnly(context.Background(), bomb)
	var tl *imgcheck.TooLargeError
	if !errors.As(err, &tl) {
		t.Fatalf("a 2 MiB label must be refused, got %v", err)
	}
	t.Logf("bomb refused: %v", err)

	if err := chk.CheckOnly(context.Background(), push+"/proj/missing:v1"); !errors.Is(err, imgcheck.ErrNotInRegistry) {
		t.Fatalf("missing image: %v", err)
	}
}
