package dbmgr

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/agent/internal/deploy"
	"github.com/ashis05/modulo/agent/internal/secrets"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
)

type fakeInjectStore struct {
	links []db.ListLinksForAppRow
	// statuses[i] is what the i-th GetDatabase call reports; the last repeats.
	statuses []string
	// errs[i] is the databases.error the i-th GetDatabase call reports (optional).
	errs []string
	gets int
}

func (f *fakeInjectStore) ListLinksForApp(context.Context, uuid.UUID) ([]db.ListLinksForAppRow, error) {
	return f.links, nil
}

func (f *fakeInjectStore) GetDatabase(_ context.Context, id uuid.UUID) (db.Database, error) {
	i := f.gets
	if i >= len(f.statuses) {
		i = len(f.statuses) - 1
	}
	f.gets++
	for _, l := range f.links {
		if l.ID == id {
			r := linkRowDatabase(l)
			r.Status = f.statuses[i]
			if len(f.errs) > 0 {
				j := min(i, len(f.errs)-1)
				r.Error = pgtype.Text{String: f.errs[j], Valid: f.errs[j] != ""}
			}
			return r, nil
		}
	}
	return db.Database{}, errors.New("no such database")
}

type fakeOpen struct{ err error }

func (o fakeOpen) OpenSealed(sealed []byte, _ string) (secrets.Secret, error) {
	if o.err != nil {
		return secrets.Secret{}, o.err
	}
	return secrets.NewSecret(strings.TrimPrefix(string(sealed), "sealed:")), nil
}

func link(kind, slug, key, status, pw string) db.ListLinksForAppRow {
	return db.ListLinksForAppRow{
		EnvKey: key, ID: uuid.New(), Slug: slug, Kind: kind, Status: status,
		SealedPassword: []byte("sealed:" + pw),
	}
}

func TestOverlayNoLinks(t *testing.T) {
	env, sec, err := overlay(context.Background(), &fakeInjectStore{}, fakeOpen{}, time.Millisecond, time.Second, uuid.New())
	if env != nil || sec != nil || err != nil {
		t.Fatalf("an app without links must get nothing: %v %v %v", env, sec, err)
	}
}

func TestOverlayURLsAndSecrets(t *testing.T) {
	st := &fakeInjectStore{links: []db.ListLinksForAppRow{
		link("postgres", "main", "DATABASE_URL", "ready", "pgpassword1234"),
		link("redis", "cache", "REDIS_URL", "ready", "redispassword5678"),
	}}
	env, sec, err := overlay(context.Background(), st, fakeOpen{}, time.Millisecond, time.Second, uuid.New())
	if err != nil {
		t.Fatal(err)
	}
	if got, want := env["DATABASE_URL"], "postgres://app:pgpassword1234@main:5432/app?sslmode=disable"; got != want {
		t.Fatalf("pg url %q", got)
	}
	if got, want := env["REDIS_URL"], "redis://app:redispassword5678@cache:6379/0"; got != want {
		t.Fatalf("redis url %q", got)
	}
	want := map[string]bool{env["DATABASE_URL"]: true, "pgpassword1234": true, env["REDIS_URL"]: true, "redispassword5678": true}
	if len(sec) != 4 {
		t.Fatalf("secrets %d", len(sec))
	}
	for _, s := range sec {
		if !want[s] {
			t.Fatalf("unexpected secret registered")
		}
	}
}

func TestOverlayWaitsUntilReady(t *testing.T) {
	st := &fakeInjectStore{
		links:    []db.ListLinksForAppRow{link("postgres", "main", "DATABASE_URL", "creating", "pw-abcdef")},
		statuses: []string{"creating", "restarting", "ready"},
	}
	env, _, err := overlay(context.Background(), st, fakeOpen{}, time.Millisecond, 5*time.Second, uuid.New())
	if err != nil || env["DATABASE_URL"] == "" {
		t.Fatalf("%v %v", env, err)
	}
	if st.gets != 3 {
		t.Fatalf("polled %d times", st.gets)
	}
}

func TestOverlayTimeout(t *testing.T) {
	st := &fakeInjectStore{
		links:    []db.ListLinksForAppRow{link("postgres", "main", "DATABASE_URL", "creating", "pw-abcdef")},
		statuses: []string{"creating"},
	}
	start := time.Now()
	_, _, err := overlay(context.Background(), st, fakeOpen{}, 5*time.Millisecond, 40*time.Millisecond, uuid.New())
	var nr *deploy.DatabaseNotReadyError
	if !errors.As(err, &nr) || nr.Slug != "main" {
		t.Fatalf("want not ready, got %v", err)
	}
	if time.Since(start) > 2*time.Second {
		t.Fatal("did not stop at the deadline")
	}
}

func TestOverlayContextCancel(t *testing.T) {
	st := &fakeInjectStore{
		links:    []db.ListLinksForAppRow{link("postgres", "main", "DATABASE_URL", "creating", "pw-abcdef")},
		statuses: []string{"creating"},
	}
	ctx, cancel := context.WithCancel(context.Background())
	go func() { time.Sleep(20 * time.Millisecond); cancel() }()
	_, _, err := overlay(ctx, st, fakeOpen{}, time.Hour, time.Hour, uuid.New())
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("want canceled, got %v", err)
	}
}

func TestOverlayErrorStatusFailsAtOnce(t *testing.T) {
	row := link("postgres", "main", "DATABASE_URL", "error", "pw-abcdef")
	row.Error = pgtype.Text{String: "The data volume is missing.", Valid: true}
	st := &fakeInjectStore{links: []db.ListLinksForAppRow{row}}
	_, _, err := overlay(context.Background(), st, fakeOpen{}, time.Hour, time.Hour, uuid.New())
	var nr *deploy.DatabaseNotReadyError
	if !errors.As(err, &nr) {
		t.Fatalf("got %v", err)
	}
	want := "Database `main` is not ready (error: The data volume is missing.). Fix it on the Databases page, then redeploy."
	if err.Error() != want {
		t.Fatalf("message %q", err.Error())
	}
}

func TestOverlayDeletingFailsAtOnce(t *testing.T) {
	st := &fakeInjectStore{links: []db.ListLinksForAppRow{link("redis", "cache", "REDIS_URL", "deleting", "pw-abcdef")}}
	_, _, err := overlay(context.Background(), st, fakeOpen{}, time.Hour, time.Hour, uuid.New())
	var nr *deploy.DatabaseNotReadyError
	if !errors.As(err, &nr) {
		t.Fatalf("got %v", err)
	}
}

func TestOverlayUnopenablePasswordLeaksNothing(t *testing.T) {
	st := &fakeInjectStore{links: []db.ListLinksForAppRow{link("postgres", "main", "DATABASE_URL", "ready", "pw-abcdef")}}
	_, _, err := overlay(context.Background(), st, fakeOpen{err: secrets.ErrCannotOpen}, time.Millisecond, time.Second, uuid.New())
	var nr *deploy.DatabaseNotReadyError
	if !errors.As(err, &nr) || strings.Contains(err.Error(), "pw-abcdef") {
		t.Fatalf("got %v", err)
	}
}

func TestAppURLEscapesAndRejectsUnknownKind(t *testing.T) {
	u, err := appURL("postgres", "main", "p@ss:/w")
	if err != nil || strings.Contains(u[len("postgres://"):strings.LastIndex(u, "@")], "@") {
		t.Fatalf("password not escaped: %q %v", u, err)
	}
	if _, err := appURL("mysql", "x", "y"); err == nil {
		t.Fatal("unknown kind accepted")
	}
}

func TestOverlayWaitsWhileRotationPending(t *testing.T) {
	l := link("postgres", "main", "DATABASE_URL", "ready", "pw-abcdef")
	l.Error = pgtype.Text{String: RotationMarker, Valid: true}
	st := &fakeInjectStore{
		links:    []db.ListLinksForAppRow{l},
		statuses: []string{"ready", "ready", "ready"},
		errs:     []string{RotationMarker, RotationMarker, ""},
	}
	env, _, err := overlay(context.Background(), st, fakeOpen{}, time.Millisecond, 5*time.Second, uuid.New())
	if err != nil || env["DATABASE_URL"] == "" {
		t.Fatalf("%v %v", env, err)
	}
	if st.gets != 3 {
		t.Fatalf("polled %d times, want 3 (kept waiting while the marker was set)", st.gets)
	}
}

func TestOverlayRotationPendingTimesOutAndNeverReturnsThePassword(t *testing.T) {
	l := link("postgres", "main", "DATABASE_URL", "ready", "pw-abcdef")
	l.Error = pgtype.Text{String: RotationMarker, Valid: true}
	st := &fakeInjectStore{links: []db.ListLinksForAppRow{l}, statuses: []string{"ready"}, errs: []string{RotationMarker}}
	env, sec, err := overlay(context.Background(), st, fakeOpen{}, 5*time.Millisecond, 40*time.Millisecond, uuid.New())
	var nr *deploy.DatabaseNotReadyError
	if !errors.As(err, &nr) || nr.Slug != "main" || !strings.Contains(nr.Detail, "rotation") {
		t.Fatalf("want a not-ready error about the rotation, got %v", err)
	}
	if env != nil || sec != nil || strings.Contains(err.Error(), "pw-abcdef") {
		t.Fatal("a pending rotation must not hand out the new password")
	}
}
