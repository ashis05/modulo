// Package events processes stored GitHub webhook deliveries (the
// github_event job). The webhook route has already verified the signature;
// this code trusts the stored payload's shape but not its values.
package events

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/agent/internal/deps"
	"github.com/ashis05/modulo/agent/internal/queue"
	"github.com/ashis05/modulo/contracts"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Handler returns the handler for the "github_event" job type.
func Handler(d deps.Deps) queue.Handler {
	return func(ctx context.Context, job db.Job) error {
		var p contracts.GithubEventPayload
		if err := json.Unmarshal(job.Payload, &p); err != nil {
			return queue.Permanent(fmt.Errorf("bad github_event payload: %w", err))
		}
		id, err := uuid.Parse(p.DeliveryID)
		if err != nil {
			return queue.Permanent(fmt.Errorf("bad delivery id: %w", err))
		}
		return Process(ctx, d, id)
	}
}

// Process handles one delivery inside a single transaction, so a retry never
// sees half of it applied and a delivery never creates a second build.
func Process(ctx context.Context, d deps.Deps, deliveryID uuid.UUID) error {
	delivery, err := d.Q.GetDelivery(ctx, deliveryID)
	if errors.Is(err, pgx.ErrNoRows) {
		return queue.Permanent(fmt.Errorf("delivery %s not found", deliveryID))
	}
	if err != nil {
		return fmt.Errorf("load delivery: %w", err)
	}
	log := d.Log.With("delivery", deliveryID.String(), "event", delivery.Event)
	if delivery.ProcessedAt != nil {
		log.Info("delivery already processed")
		return nil
	}

	tx, err := d.Pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	q := d.Q.WithTx(tx)

	switch delivery.Event {
	case "installation":
		err = onInstallation(ctx, q, log, delivery.Payload)
	case "installation_repositories":
		err = onInstallationRepos(ctx, q, log, delivery.Payload)
	case "push":
		err = onPush(ctx, q, log, delivery)
	default:
		log.Info("event ignored")
	}
	if err != nil {
		return err
	}
	if err := q.MarkDeliveryProcessed(ctx, deliveryID); err != nil {
		return fmt.Errorf("mark processed: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit: %w", err)
	}
	return nil
}

type logger interface {
	Info(msg string, args ...any)
	Warn(msg string, args ...any)
}

func upsertInstallation(ctx context.Context, q *db.Queries, in installation) error {
	if err := q.UpsertInstallation(ctx, db.UpsertInstallationParams{
		InstallationID: in.ID, AccountLogin: in.Account.Login, AccountType: accountType(in.Account.Type),
	}); err != nil {
		return fmt.Errorf("upsert installation %d: %w", in.ID, err)
	}
	return nil
}

func upsertRepos(ctx context.Context, q *db.Queries, installationID int64, repos []repo) error {
	for _, r := range repos {
		if r.ID <= 0 || r.FullName == "" {
			continue
		}
		if err := q.UpsertRepo(ctx, db.UpsertRepoParams{
			RepoID: r.ID, InstallationID: installationID, FullName: r.FullName,
			Private: r.Private, DefaultBranch: defaultBranchPlaceholder,
		}); err != nil {
			return fmt.Errorf("upsert repo %d: %w", r.ID, err)
		}
	}
	return nil
}

func onInstallation(ctx context.Context, q *db.Queries, log logger, payload []byte) error {
	e, err := ParseInstallation(payload)
	if err != nil {
		return queue.Permanent(err)
	}
	id := e.Installation.ID
	now := time.Now()
	switch e.Action {
	case "created", "unsuspend":
		if err := upsertInstallation(ctx, q, e.Installation); err != nil {
			return err
		}
		if err := q.SuspendInstallation(ctx, db.SuspendInstallationParams{InstallationID: id, SuspendedAt: nil}); err != nil {
			return fmt.Errorf("clear suspension: %w", err)
		}
		if err := upsertRepos(ctx, q, id, e.Repositories); err != nil {
			return err
		}
		log.Info("installation stored", "installation_id", id, "action", e.Action, "repos", len(e.Repositories))
	case "new_permissions_accepted":
		if err := upsertInstallation(ctx, q, e.Installation); err != nil {
			return err
		}
		log.Info("installation permissions updated", "installation_id", id)
	case "suspend":
		if err := upsertInstallation(ctx, q, e.Installation); err != nil {
			return err
		}
		if err := q.SuspendInstallation(ctx, db.SuspendInstallationParams{InstallationID: id, SuspendedAt: &now}); err != nil {
			return fmt.Errorf("suspend installation: %w", err)
		}
		log.Info("installation suspended", "installation_id", id)
	case "deleted":
		used, err := q.CountAppsUsingInstallation(ctx, id)
		if err != nil {
			return fmt.Errorf("count apps: %w", err)
		}
		if used > 0 {
			// Apps still point at these repos: keep the rows, but stop
			// building (suspended installations are skipped on push).
			if err := q.SuspendInstallation(ctx, db.SuspendInstallationParams{InstallationID: id, SuspendedAt: &now}); err != nil {
				return fmt.Errorf("suspend deleted installation: %w", err)
			}
			log.Warn("installation deleted on GitHub but apps still use its repos; marked suspended",
				"installation_id", id, "apps", used)
			break
		}
		if err := q.DeleteInstallation(ctx, id); err != nil {
			return fmt.Errorf("delete installation: %w", err)
		}
		log.Info("installation deleted", "installation_id", id)
	default:
		log.Info("installation action ignored", "action", e.Action)
	}
	return nil
}

func onInstallationRepos(ctx context.Context, q *db.Queries, log logger, payload []byte) error {
	e, err := ParseInstallationRepos(payload)
	if err != nil {
		return queue.Permanent(err)
	}
	id := e.Installation.ID
	switch e.Action {
	case "added":
		// Upsert the installation too, in case its "created" delivery never
		// reached us.
		if err := upsertInstallation(ctx, q, e.Installation); err != nil {
			return err
		}
		if err := upsertRepos(ctx, q, id, e.RepositoriesAdded); err != nil {
			return err
		}
		log.Info("repos added", "installation_id", id, "repos", len(e.RepositoriesAdded))
	case "removed":
		for _, r := range e.RepositoriesRemoved {
			n, err := q.DeleteRepo(ctx, r.ID)
			if err != nil {
				return fmt.Errorf("delete repo %d: %w", r.ID, err)
			}
			if n == 0 {
				log.Warn("repo removed on GitHub but kept (an app uses it, or it was unknown)",
					"repo_id", r.ID, "full_name", r.FullName)
			}
		}
		log.Info("repos removed", "installation_id", id, "repos", len(e.RepositoriesRemoved))
	default:
		log.Info("installation_repositories action ignored", "action", e.Action)
	}
	return nil
}
