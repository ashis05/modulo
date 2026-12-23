package tail

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/ashis05/modulo/agent/internal/dockerx"
	"github.com/ashis05/modulo/agent/internal/obs"
	"github.com/ashis05/modulo/agent/internal/obs/redact"
)

// A container restart reloads the target's values. When none is new, the tail
// keeps the redactor it has: nothing is built, whatever the size of the env.
func TestReloadWithNoNewValuesBuildsNothing(t *testing.T) {
	vals := []string{strings.Repeat("<>&/\"", 2000) + "-one", strings.Repeat("secret-two-", 50)}
	red, err := redact.Build(vals)
	if err != nil {
		t.Fatal(err)
	}
	fake := &dockerx.Fake{}
	fake.SetEnv("c1", dockerx.EnvVar{Key: "A", Value: vals[0]})
	var loads atomic.Int32
	m := &Manager{Docker: fake, LoadValues: func(context.Context, obs.Target) ([]string, error) {
		loads.Add(1)
		return append([]string(nil), vals...), nil
	}}
	s := &session{m: m, red: red, ctx: context.Background()}
	for i := 0; i < 5; i++ {
		exists, err := s.prepareRedaction("c1", true)
		if err != nil || !exists {
			t.Fatalf("exists %v err %v", exists, err)
		}
		if s.red != red {
			t.Fatalf("reload %d built a new redactor for the same values", i)
		}
	}
	if loads.Load() != 5 {
		t.Fatalf("loads %d", loads.Load())
	}
	// A new value in the container: one build, old values kept.
	fake.SetEnv("c1", dockerx.EnvVar{Key: "A", Value: "brand-new-container-value"})
	if _, err := s.prepareRedaction("c1", true); err != nil || s.red == red {
		t.Fatalf("a new value must give a new redactor: %v", err)
	}
	for _, v := range []string{vals[1], "brand-new-container-value"} {
		if out := s.red.Redact("x " + v + " y"); strings.Contains(out, v) {
			t.Fatalf("%q is not hidden", v)
		}
	}
}
