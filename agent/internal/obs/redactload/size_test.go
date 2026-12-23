package redactload

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/agent/internal/dockerx"
	"github.com/ashis05/modulo/agent/internal/obs"
	"github.com/ashis05/modulo/agent/internal/obs/redact"
	"github.com/ashis05/modulo/agent/internal/secrets"
	"github.com/ashis05/modulo/contracts"
)

// countingStore counts reads of the values.
type countingStore struct {
	store
	reads *int
}

func (c countingStore) ListSealedForApp(ctx context.Context, p db.ListSealedForAppParams) ([]db.ListSealedForAppRow, error) {
	*c.reads++
	return c.store.ListSealedForApp(ctx, p)
}

type countingOpener struct{ opened *int }

func (c countingOpener) OpenSealed(s []byte, k string) (secrets.Secret, error) {
	*c.opened++
	return opener{}.OpenSealed(s, k)
}

func TestSizeIsCheckedInSQLBeforeAnyValueIsReadOrOpened(t *testing.T) {
	target := obs.Target{Kind: contracts.ObsTargetApp, ID: id, ProjectID: proj}
	for name, sz := range map[string]db.ObsAppSealedSizesRow{
		"too many values": {N: 5000, Bytes: 1000},
		"too many bytes":  {N: 10, Bytes: 100 << 20},
	} {
		reads, opened := 0, 0
		sz := sz
		st := countingStore{store: store{
			env:   []db.ListSealedForAppRow{{Key: "K", SealedValue: []byte("some-value")}},
			sizes: &sz,
		}, reads: &reads}
		r, err := Load(context.Background(), st, countingOpener{&opened}, target)
		if !errors.Is(err, ErrUnavailable) || r != nil {
			t.Errorf("%s: got %v, %v", name, r, err)
		}
		if reads != 0 || opened != 0 {
			t.Errorf("%s: %d reads and %d opens happened before the size check", name, reads, opened)
		}
	}
}

func TestLoadFailsWhenTheRealValuesAreOverTheCaps(t *testing.T) {
	// The size query says fine but the opened value is too big: still an error.
	big := strings.Repeat("x", redact.MaxValueBytes+1)
	st := store{env: []db.ListSealedForAppRow{{Key: "K", SealedValue: []byte(big)}}, sizes: &db.ObsAppSealedSizesRow{N: 1, Bytes: 10}}
	if _, err := Load(context.Background(), st, opener{}, obs.Target{Kind: contracts.ObsTargetApp, ID: id, ProjectID: proj}); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("got %v", err)
	}
}

func TestContainerValuesSkipPortAndHostname(t *testing.T) {
	f := &dockerx.Fake{}
	f.SetEnv("c1", dockerx.EnvVar{Key: "PORT", Value: "3000"}, dockerx.EnvVar{Key: "HOSTNAME", Value: "0.0.0.0"},
		dockerx.EnvVar{Key: "DB_PASSWORD", Value: "old-password-1234"})
	vals, exists, err := ContainerValues(context.Background(), f, "c1")
	if err != nil || !exists || len(vals) != 1 || vals[0] != "old-password-1234" {
		t.Fatalf("%v %v %v", vals, exists, err)
	}
	if _, exists, err := ContainerValues(context.Background(), f, "nope"); exists || err != nil {
		t.Fatalf("a missing container is not an error: %v %v", exists, err)
	}
	f.Obs.EnvErr = map[string]error{"c2": errors.New("daemon down with old-password-1234")}
	_, _, err = ContainerValues(context.Background(), f, "c2")
	if !errors.Is(err, ErrUnavailable) || strings.Contains(err.Error(), "old-password") {
		t.Fatalf("inspect failure: %v", err)
	}
	r, ok, err := WithContainer(context.Background(), f, "c1", redact.New([]string{"new-password-5678"}))
	if err != nil || !ok {
		t.Fatal(err, ok)
	}
	if got := r.Redact("old-password-1234 new-password-5678 port 3000"); strings.Contains(got, "password") || !strings.Contains(got, "3000") {
		t.Fatalf("%q", got)
	}
}
