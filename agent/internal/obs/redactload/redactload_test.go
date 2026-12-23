package redactload

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/agent/internal/dbmgr"
	"github.com/ashis05/modulo/agent/internal/deps"
	"github.com/ashis05/modulo/agent/internal/obs"
	"github.com/ashis05/modulo/agent/internal/secrets"
	"github.com/ashis05/modulo/contracts"
	"github.com/google/uuid"
)

// sealed values in these tests are the plain text; the opener returns them as is
// (and fails on the marker "BAD").
type opener struct{}

func (opener) OpenSealed(sealed []byte, _ string) (secrets.Secret, error) {
	if string(sealed) == "BAD" {
		return secrets.Secret{}, errors.New("cannot open")
	}
	return secrets.NewSecret(string(sealed)), nil
}

type store struct {
	env   []db.ListSealedForAppRow
	links []db.ListLinksForAppRow
	db    db.Database
	err   error
	sizes *db.ObsAppSealedSizesRow // what the size query says (default: the rows' own)
}

func (s store) ObsAppSealedSizes(context.Context, db.ObsAppSealedSizesParams) (db.ObsAppSealedSizesRow, error) {
	n, b := len(s.env), 0
	for _, e := range s.env {
		b += len(e.SealedValue)
	}
	if s.sizes != nil {
		return *s.sizes, s.err
	}
	return db.ObsAppSealedSizesRow{N: int32(n), Bytes: int64(b)}, s.err
}
func (s store) ListSealedForApp(context.Context, db.ListSealedForAppParams) ([]db.ListSealedForAppRow, error) {
	return s.env, s.err
}
func (s store) ListLinksForApp(context.Context, uuid.UUID) ([]db.ListLinksForAppRow, error) {
	return s.links, s.err
}
func (s store) GetDatabase(context.Context, uuid.UUID) (db.Database, error) { return s.db, s.err }

var (
	proj = uuid.New()
	id   = uuid.New()
)

func TestAppRedactorHidesEnvAndLinkedDatabases(t *testing.T) {
	url, _ := dbmgr.AppURL("postgres", "main", "link-pw-9f8e7d")
	st := store{
		env:   []db.ListSealedForAppRow{{Key: "SECRET_TEST", SealedValue: []byte("env-secret-value")}},
		links: []db.ListLinksForAppRow{{Kind: "postgres", Slug: "main", SealedPassword: []byte("link-pw-9f8e7d")}},
	}
	r, err := Load(context.Background(), st, opener{}, obs.Target{Kind: contracts.ObsTargetApp, ID: id, ProjectID: proj})
	if err != nil {
		t.Fatal(err)
	}
	got := r.Redact("a env-secret-value b link-pw-9f8e7d c " + url)
	for _, leak := range []string{"env-secret-value", "link-pw-9f8e7d"} {
		if strings.Contains(got, leak) {
			t.Fatalf("%q leaked in %q", leak, got)
		}
	}
}

func TestDatabaseRedactorHidesEveryPasswordAndTheURL(t *testing.T) {
	row := db.Database{
		ID: id, ProjectID: proj, Kind: "redis", Slug: "cache",
		SealedPassword: []byte("app-pw-111111"), SealedRoPassword: []byte("ro-pw-222222"),
		SealedRwPassword: []byte("rw-pw-333333"), SealedAdminPassword: []byte("admin-pw-444444"),
	}
	r, err := Load(context.Background(), store{db: row}, opener{}, obs.Target{Kind: contracts.ObsTargetDatabase, ID: id, ProjectID: proj})
	if err != nil {
		t.Fatal(err)
	}
	url, _ := dbmgr.AppURL("redis", "cache", "app-pw-111111")
	got := r.Redact("x app-pw-111111 ro-pw-222222 rw-pw-333333 admin-pw-444444 " + url)
	if strings.Contains(got, "-pw-") || strings.Contains(got, "cache:6379") {
		t.Fatalf("%q", got)
	}
}

func TestLoadFailsWhenAnyValueCannotBeReadOrOpened(t *testing.T) {
	target := obs.Target{Kind: contracts.ObsTargetApp, ID: id, ProjectID: proj}
	cases := map[string]struct {
		st store
		tg obs.Target
	}{
		"env cannot be opened":  {store{env: []db.ListSealedForAppRow{{Key: "K", SealedValue: []byte("BAD")}}}, target},
		"link cannot be opened": {store{links: []db.ListLinksForAppRow{{Kind: "postgres", Slug: "m", SealedPassword: []byte("BAD")}}}, target},
		"query fails":           {store{err: errors.New("db down")}, target},
		"database of another project": {store{db: db.Database{ProjectID: uuid.New(), SealedPassword: []byte("pw-123456")}},
			obs.Target{Kind: contracts.ObsTargetDatabase, ID: id, ProjectID: proj}},
		"database password cannot be opened": {store{db: db.Database{ProjectID: proj, Kind: "postgres", SealedPassword: []byte("BAD")}},
			obs.Target{Kind: contracts.ObsTargetDatabase, ID: id, ProjectID: proj}},
		"unknown kind": {store{}, obs.Target{Kind: "other", ID: id, ProjectID: proj}},
	}
	for name, c := range cases {
		r, err := Load(context.Background(), c.st, opener{}, c.tg)
		if !errors.Is(err, ErrUnavailable) || r != nil {
			t.Errorf("%s: got %v, %v", name, r, err)
		}
		if err != nil && strings.Contains(err.Error(), "BAD") {
			t.Errorf("%s: error carries a value", name)
		}
	}
	// No agent key at all.
	if _, err := ForTarget(context.Background(), deps.Deps{}, target); !errors.Is(err, ErrUnavailable) {
		t.Errorf("no key: %v", err)
	}
}
