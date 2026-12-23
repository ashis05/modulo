package handlers

import (
	"context"
	"errors"
	"testing"

	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/agent/internal/deploy"
	"github.com/ashis05/modulo/agent/internal/secrets"
	"github.com/google/uuid"
)

type fakeApps struct{ project uuid.UUID }

func (f fakeApps) GetApp(context.Context, uuid.UUID) (db.GetAppRow, error) {
	return db.GetAppRow{ProjectID: f.project}, nil
}

type fakeOpener struct {
	vals map[string]secrets.Secret
	err  error
	got  uuid.UUID
}

func (f *fakeOpener) LoadEnv(_ context.Context, p, _ uuid.UUID) (map[string]secrets.Secret, error) {
	f.got = p
	return f.vals, f.err
}

func TestSealedEnv(t *testing.T) {
	proj := uuid.New()
	op := &fakeOpener{vals: map[string]secrets.Secret{"A": secrets.NewSecret("one")}}
	out, err := sealedEnv{q: fakeApps{proj}, sec: op}.LoadEnv(context.Background(), uuid.New())
	if err != nil || out["A"] != "one" || op.got != proj {
		t.Fatalf("got %v %v project %v", out, err, op.got)
	}

	op = &fakeOpener{err: &secrets.OpenError{Key: "DB_URL"}}
	_, err = sealedEnv{q: fakeApps{proj}, sec: op}.LoadEnv(context.Background(), uuid.New())
	var ev *deploy.EnvValueError
	if !errors.As(err, &ev) || ev.Key != "DB_URL" {
		t.Fatalf("want EnvValueError for DB_URL, got %v", err)
	}
}

func TestSealedEnvDatabaseLinks(t *testing.T) {
	proj := uuid.New()
	op := &fakeOpener{vals: map[string]secrets.Secret{
		"A":            secrets.NewSecret("one"),
		"DATABASE_URL": secrets.NewSecret("old"),
	}}
	url := "postgres://app:pw@main:5432/app"
	ov := func(context.Context, uuid.UUID) (map[string]string, []string, error) {
		return map[string]string{"DATABASE_URL": url}, []string{url, "pw"}, nil
	}
	out, sec, notes, err := sealedEnv{q: fakeApps{proj}, sec: op, overlay: ov}.LoadEnvOverlay(context.Background(), uuid.New())
	if err != nil {
		t.Fatal(err)
	}
	if out["DATABASE_URL"] != url || out["A"] != "one" {
		t.Fatalf("link must win over variables: %v", out)
	}
	if len(sec) != 2 || len(notes) != 1 || notes[0] != "env DATABASE_URL is replaced by a database link" {
		t.Fatalf("secrets %d notes %v", len(sec), notes)
	}

	// No overlay: exactly the old behaviour.
	out, sec, notes, err = sealedEnv{q: fakeApps{proj}, sec: op}.LoadEnvOverlay(context.Background(), uuid.New())
	if err != nil || out["DATABASE_URL"] != "old" || sec != nil || notes != nil {
		t.Fatalf("%v %v %v %v", out, sec, notes, err)
	}

	// The overlay's typed error passes through untouched.
	bad := func(context.Context, uuid.UUID) (map[string]string, []string, error) {
		return nil, nil, &deploy.DatabaseNotReadyError{Slug: "main", Status: "error", Detail: "x"}
	}
	_, err = sealedEnv{q: fakeApps{proj}, sec: op, overlay: bad}.LoadEnv(context.Background(), uuid.New())
	var nr *deploy.DatabaseNotReadyError
	if !errors.As(err, &nr) {
		t.Fatalf("got %v", err)
	}
}
