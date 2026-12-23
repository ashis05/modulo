package handlers

import (
	"context"
	"errors"
	"fmt"

	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/agent/internal/deploy"
	"github.com/ashis05/modulo/agent/internal/snapshot"
	"github.com/google/uuid"
)

// linkLister is the part of db.Queries the pre-release hook reads.
type linkLister interface {
	ListLinksForApp(ctx context.Context, appID uuid.UUID) ([]db.ListLinksForAppRow, error)
}

// releaseSnapshotter is the part of snapshot.Manager the hook calls.
type releaseSnapshotter interface {
	TakeForRelease(ctx context.Context, runID, appID, databaseID uuid.UUID) (snapshot.Result, error)
}

// preRelease is deploy.Ports.PreRelease: before a release command runs, take
// a snapshot of every database linked to the app, one after another. A skip (too
// large, budget full, not Postgres) is a warning in the log and the release goes
// on. Any error blocks the release (the snapshot is what
// makes a rollback safe): the hook returns it, and the deploy fails with the old
// version still serving. The log line carries a fixed code, never the error text.
func preRelease(q linkLister, m releaseSnapshotter) deploy.PreReleaseFunc {
	return func(ctx context.Context, in deploy.PreReleaseInput) error {
		links, err := q.ListLinksForApp(ctx, in.D.AppID)
		if err != nil {
			in.Log("Could not list the databases linked to this app")
			return fmt.Errorf("list links: %w", err)
		}
		for _, l := range links {
			res, err := m.TakeForRelease(ctx, in.RunID, in.D.AppID, l.ID)
			if err != nil {
				code := "internal"
				var se *snapshot.Error
				if errors.As(err, &se) {
					code = se.Code
				}
				in.Log("Snapshot of %s failed (%s)", l.Slug, code)
				return err
			}
			if res.DatabaseSlug == "" {
				res.DatabaseSlug = l.Slug
			}
			if res.Skip != snapshot.SkipNone {
				in.Log("Warning: %s", res.Line())
				continue
			}
			in.Log("%s", res.Line())
		}
		return nil
	}
}
