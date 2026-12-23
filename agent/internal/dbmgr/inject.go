package dbmgr

import (
	"context"
	"fmt"
	"net/url"
	"time"

	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/agent/internal/deploy"
	"github.com/ashis05/modulo/agent/internal/deps"
	"github.com/ashis05/modulo/agent/internal/secrets"
	"github.com/google/uuid"
)

// How long a deploy waits for a linked database that is still starting (a new
// modulo.yml database on the first deploy), and how often it looks.
const (
	readyTimeout = 120 * time.Second
	readyPoll    = 2 * time.Second
)

// overlayStore is the part of *db.Queries the overlay uses.
type overlayStore interface {
	ListLinksForApp(ctx context.Context, appID uuid.UUID) ([]db.ListLinksForAppRow, error)
	GetDatabase(ctx context.Context, id uuid.UUID) (db.Database, error)
}

// overlayOpener is the part of secrets.Service the overlay uses.
type overlayOpener interface {
	OpenSealed(sealed []byte, keyID string) (secrets.Secret, error)
}

// Overlay returns the environment each linked database adds to an app's deploy:
// env[env_key] = URL, plus every value that must be redacted (URL and password).
// It waits for a database that is still starting, builds the URL fresh from the
// current password each time and stores nothing. An app with no links gets
// (nil, nil, nil) after one query. A database that is not ready after the wait
// comes back as *deploy.DatabaseNotReadyError.
func Overlay(ctx context.Context, d deps.Deps, appID uuid.UUID) (env map[string]string, secrets []string, err error) {
	if d.Q == nil {
		return nil, nil, nil
	}
	var op overlayOpener
	if d.Secrets != nil {
		op = d.Secrets
	}
	return overlay(ctx, d.Q, op, readyPoll, readyTimeout, appID)
}

func overlay(ctx context.Context, st overlayStore, op overlayOpener, poll, timeout time.Duration, appID uuid.UUID) (map[string]string, []string, error) {
	links, err := st.ListLinksForApp(ctx, appID)
	if err != nil {
		return nil, nil, fmt.Errorf("list database links: %w", err)
	}
	if len(links) == 0 {
		return nil, nil, nil
	}
	env := make(map[string]string, len(links))
	var sec []string
	deadline := time.Now().Add(timeout)
	for _, l := range links {
		row, err := waitReady(ctx, st, l, poll, deadline)
		if err != nil {
			return nil, nil, err
		}
		if op == nil || len(row.SealedPassword) == 0 {
			return nil, nil, &deploy.DatabaseNotReadyError{Slug: row.Slug, Detail: "its password is not available"}
		}
		pw, err := op.OpenSealed(row.SealedPassword, row.KeyID.String)
		if err != nil {
			return nil, nil, &deploy.DatabaseNotReadyError{Slug: row.Slug, Detail: "its password could not be opened"}
		}
		u, err := appURL(row.Kind, row.Slug, pw.Value())
		if err != nil {
			return nil, nil, err
		}
		env[l.EnvKey] = u
		sec = append(sec, u, pw.Value())
	}
	return env, sec, nil
}

// waitReady returns the database row once status is ready and no password
// rotation is pending. error and deleting fail at once; creating, restarting
// and a pending rotation are polled until the deadline.
func waitReady(ctx context.Context, st overlayStore, l db.ListLinksForAppRow, poll time.Duration, deadline time.Time) (db.Database, error) {
	row := linkRowDatabase(l)
	for {
		switch row.Status {
		case "ready":
			// A pending rotation means the row holds a password the database
			// does not accept yet: keep waiting until reconcile or the rotate
			// job applies it and clears the marker.
			if !RotationPending(row) {
				return row, nil
			}
		case "error":
			return row, &deploy.DatabaseNotReadyError{Slug: row.Slug, Status: "error", Detail: row.Error.String}
		case "deleting":
			return row, &deploy.DatabaseNotReadyError{Slug: row.Slug, Status: "deleting", Detail: "it is being deleted"}
		}
		if !time.Now().Before(deadline) {
			if RotationPending(row) {
				return row, &deploy.DatabaseNotReadyError{Slug: row.Slug, Status: row.Status, Detail: "a password rotation is still being applied"}
			}
			return row, &deploy.DatabaseNotReadyError{Slug: row.Slug, Status: row.Status, Detail: "it is still " + row.Status}
		}
		t := time.NewTimer(poll)
		select {
		case <-ctx.Done():
			t.Stop()
			return row, ctx.Err()
		case <-t.C:
		}
		fresh, err := st.GetDatabase(ctx, row.ID)
		if err != nil {
			return row, fmt.Errorf("reload database: %w", err)
		}
		row = fresh
	}
}

// linkRowDatabase copies the joined database columns into a db.Database.
func linkRowDatabase(l db.ListLinksForAppRow) db.Database {
	return db.Database{
		ID: l.ID, ProjectID: l.ProjectID, Slug: l.Slug, Kind: l.Kind, Version: l.Version,
		Status: l.Status, Health: l.Health, HealthAt: l.HealthAt, Error: l.Error,
		ContainerName: l.ContainerName, VolumeName: l.VolumeName, ImageRef: l.ImageRef,
		SealedPassword: l.SealedPassword, SealedRoPassword: l.SealedRoPassword,
		SealedRwPassword: l.SealedRwPassword, SealedAdminPassword: l.SealedAdminPassword,
		KeyID: l.KeyID, MemoryMb: l.MemoryMb, CpuMillis: l.CpuMillis, DiskQuotaMb: l.DiskQuotaMb,
		CreatedVia: l.CreatedVia, SourceAppID: l.SourceAppID,
	}
}

// appURL builds the connection URL. The host is the slug alias on the
// project network, so it survives a recreate. No TLS inside the project network.
func appURL(kind, slug, password string) (string, error) {
	switch kind {
	case "postgres":
		u := url.URL{Scheme: "postgres", User: url.UserPassword("app", password), Host: slug + ":5432", Path: "/app", RawQuery: "sslmode=disable"}
		return u.String(), nil
	case "redis":
		u := url.URL{Scheme: "redis", User: url.UserPassword("app", password), Host: slug + ":6379", Path: "/0"}
		return u.String(), nil
	}
	return "", fmt.Errorf("unknown database kind %q", kind)
}

// AppURL is the connection URL an app gets for a linked database. Exported so
// the observability redactor can hide exactly what the deploy injects.
func AppURL(kind, slug, password string) (string, error) { return appURL(kind, slug, password) }
