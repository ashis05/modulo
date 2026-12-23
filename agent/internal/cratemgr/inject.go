package cratemgr

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/agent/internal/deploy"
	"github.com/ashis05/modulo/agent/internal/deps"
	"github.com/ashis05/modulo/agent/internal/secrets"
	"github.com/ashis05/modulo/contracts"
	"github.com/google/uuid"
)

// How long a deploy waits for a link that is still being made (a new modulo.yml crate on
// its first deploy), and how often it looks.
const (
	readyTimeout = 120 * time.Second
	readyPoll    = 2 * time.Second
)

// overlayStore is the part of *db.Queries the overlay uses.
type overlayStore interface {
	ListBucketLinksForApp(ctx context.Context, appID uuid.UUID) ([]db.ListBucketLinksForAppRow, error)
	GetPlatformBaseDomain(ctx context.Context) (string, error)
}

// overlayOpener is the part of secrets.Service the overlay uses.
type overlayOpener interface {
	OpenSealed(sealed []byte, keyID string) (secrets.Secret, error)
}

// Overlay returns the environment each ready crate link adds to an app's deploy: for
// every link <prefix>ENDPOINT, REGION, BUCKET, ACCESS_KEY_ID, SECRET_ACCESS_KEY and
// FORCE_PATH_STYLE (contracts.CrateEnvNames), plus every value that must be redacted
// (the access key id and the secret). Nothing is stored: the secret is opened from the
// sealed row each time.
//
// A link still pending is waited for (up to 120 s); a revoking or failed link is skipped
// and noted by name only; a crate in error or being deleted comes back as
// *deploy.CrateNotReadyError. An app with no links gets (nil, nil, nil) after one query.
func Overlay(ctx context.Context, d deps.Deps, appID uuid.UUID) (env map[string]string, secrets []string, err error) {
	if d.Q == nil {
		return nil, nil, nil
	}
	var op overlayOpener
	if d.Secrets != nil {
		op = d.Secrets
	}
	return overlay(ctx, d.Q, op, d.Log, readyPoll, readyTimeout, appID)
}

func overlay(ctx context.Context, st overlayStore, op overlayOpener, log *slog.Logger, poll, timeout time.Duration, appID uuid.UUID) (map[string]string, []string, error) {
	links, err := st.ListBucketLinksForApp(ctx, appID)
	if err != nil {
		return nil, nil, fmt.Errorf("list crate links: %w", err)
	}
	if len(links) == 0 {
		return nil, nil, nil
	}
	if log == nil {
		log = slog.Default()
	}
	base, err := st.GetPlatformBaseDomain(ctx)
	if err != nil || base == "" {
		return nil, nil, &deploy.CrateNotReadyError{Slug: links[0].Slug, Detail: "the platform domain is not set"}
	}
	endpoint := "https://" + contracts.CrateHostLabel + "." + base
	env := make(map[string]string, len(links)*len(contracts.CrateEnvSuffixes))
	var sec []string
	deadline := time.Now().Add(timeout)
	for _, l := range links {
		row, err := waitReady(ctx, st, l, appID, poll, deadline)
		if err != nil {
			return nil, nil, err
		}
		switch row.LinkStatus {
		case string(contracts.CrateLinkRevoking), string(contracts.CrateLinkFailed):
			// Names only: no key, no endpoint.
			log.Info("crate link skipped: it is not ready", "crate", row.Slug, "env_prefix", row.EnvPrefix, "link_status", row.LinkStatus)
			continue
		}
		if op == nil || len(row.SealedSecret) == 0 || !row.GarageKeyID.Valid {
			return nil, nil, &deploy.CrateNotReadyError{Slug: row.Slug, Detail: "its key is not available"}
		}
		secret, err := op.OpenSealed(row.SealedSecret, row.KeyID.String)
		if err != nil {
			return nil, nil, &deploy.CrateNotReadyError{Slug: row.Slug, Detail: "its key could not be opened"}
		}
		p := row.EnvPrefix
		env[p+contracts.CrateEnvEndpoint] = endpoint
		env[p+contracts.CrateEnvRegion] = contracts.CrateRegion
		env[p+contracts.CrateEnvBucket] = row.S3Name.String
		env[p+contracts.CrateEnvAccessKeyID] = row.GarageKeyID.String
		env[p+contracts.CrateEnvSecretKey] = secret.Value()
		env[p+contracts.CrateEnvForcePathStyle] = "true"
		sec = append(sec, row.GarageKeyID.String, secret.Value())
	}
	if len(env) == 0 {
		return nil, nil, nil
	}
	return env, sec, nil
}

// waitReady returns the link's row once the link is ready (or revoking or failed, which
// the caller skips). A pending link is polled until the deadline. A crate in error or
// being deleted fails at once.
func waitReady(ctx context.Context, st overlayStore, l db.ListBucketLinksForAppRow, appID uuid.UUID, poll time.Duration, deadline time.Time) (db.ListBucketLinksForAppRow, error) {
	row := l
	for {
		switch row.BucketStatus {
		case string(contracts.CrateError):
			return row, &deploy.CrateNotReadyError{Slug: row.Slug, Status: "error", Detail: "the crate is in error"}
		case string(contracts.CrateDeleting):
			if row.LinkStatus != string(contracts.CrateLinkRevoking) {
				return row, &deploy.CrateNotReadyError{Slug: row.Slug, Status: "deleting", Detail: "it is being deleted"}
			}
		}
		switch row.LinkStatus {
		case string(contracts.CrateLinkReady):
			if row.BucketStatus == string(contracts.CrateReady) {
				return row, nil
			}
		case string(contracts.CrateLinkRevoking), string(contracts.CrateLinkFailed):
			return row, nil
		}
		if !time.Now().Before(deadline) {
			return row, &deploy.CrateNotReadyError{Slug: row.Slug, Status: row.LinkStatus, Detail: "it is still being set up"}
		}
		t := time.NewTimer(poll)
		select {
		case <-ctx.Done():
			t.Stop()
			return row, ctx.Err()
		case <-t.C:
		}
		fresh, err := st.ListBucketLinksForApp(ctx, appID)
		if err != nil {
			return row, fmt.Errorf("reload crate links: %w", err)
		}
		found := false
		for _, f := range fresh {
			if f.LinkID == row.LinkID {
				row, found = f, true
				break
			}
		}
		if !found { // removed while waiting: nothing to inject
			row.LinkStatus = string(contracts.CrateLinkRevoking)
		}
	}
}
