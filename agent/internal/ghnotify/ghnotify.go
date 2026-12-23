// Package ghnotify is the GitHub implementation of deploy.Notifier:
// the per-app commit status modulo/<app>, plus a GitHub Deployment (environment
// production) that carries the live URL.
//
// Every call is best effort. A token is minted for the call and zeroed after
// it (tokens are never kept or logged). A 403 from the
// Deployments API (the App lacks the permission) is logged once with the fix
// and otherwise ignored, so it never fails or blocks a deploy.
package ghnotify

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync/atomic"
	"time"

	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/agent/internal/deploy"
	"github.com/ashis05/modulo/agent/internal/github"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
)

// Store is the part of db.Queries the notifier uses.
type Store interface {
	GetDeploymentWithApp(ctx context.Context, id uuid.UUID) (db.GetDeploymentWithAppRow, error)
	SetDeploymentGithubID(ctx context.Context, arg db.SetDeploymentGithubIDParams) error
}

// GitHub is the part of github.Client the notifier uses.
type GitHub interface {
	InstallationToken(ctx context.Context, installationID int64, repoName string) (github.Token, error)
	// InstallationTokenWithDeployments also carries deployments:write; it fails
	// when the App lacks that permission.
	InstallationTokenWithDeployments(ctx context.Context, installationID int64, repoName string) (github.Token, error)
	CreateStatus(ctx context.Context, tok github.Token, fullName, sha string, st github.Status) error
	CreateDeployment(ctx context.Context, tok github.Token, fullName string, req github.DeploymentRequest) (int64, error)
	CreateDeploymentStatus(ctx context.Context, tok github.Token, fullName string, deploymentID int64, st github.DeploymentStatus) error
}

// ForbiddenHelp is what the owner needs to do when GitHub answers 403.
const ForbiddenHelp = "GitHub refused the Deployments API (HTTP 403). Commit statuses still work. " +
	"Fix: github.com > Settings > Developer settings > GitHub Apps > Modulo > Permissions > Repository > " +
	"Deployments: Read and write, then accept the new permission on the installation. Logged once per agent start."

// Notifier implements deploy.Notifier.
type Notifier struct {
	Store        Store
	GH           GitHub
	PanelBaseURL string
	Log          *slog.Logger

	warned atomic.Bool
}

var _ deploy.Notifier = (*Notifier)(nil)

const callTimeout = 20 * time.Second

// session is one call's token and what it may do.
type session struct {
	tok         github.Token
	deployments bool
}

func (n *Notifier) log() *slog.Logger {
	if n.Log != nil {
		return n.Log
	}
	return slog.Default()
}

func repoName(fullName string) string { return fullName[strings.LastIndexByte(fullName, '/')+1:] }

// open mints the call's token: with deployments:write if the App allows it,
// else a plain statuses token (and the missing permission is logged once).
func (n *Notifier) open(ctx context.Context, d deploy.Deployment) (session, error) {
	repo := repoName(d.FullName)
	tok, err := n.GH.InstallationTokenWithDeployments(ctx, d.InstallationID, repo)
	if err == nil {
		return session{tok: tok, deployments: true}, nil
	}
	tok, err2 := n.GH.InstallationToken(ctx, d.InstallationID, repo)
	if err2 != nil {
		return session{}, fmt.Errorf("mint github token: %w", err2)
	}
	n.warnOnce(fmt.Sprintf("could not mint a token with deployments:write: %v", err))
	return session{tok: tok}, nil
}

func (n *Notifier) warnOnce(detail string) {
	if n.warned.CompareAndSwap(false, true) {
		n.log().Warn(ForbiddenHelp, "detail", detail)
	}
}

// fresh re-reads the deployment so a GitHub deployment id stored by an earlier
// call (the caller's copy is older) is seen.
func (n *Notifier) fresh(ctx context.Context, d deploy.Deployment) deploy.Deployment {
	cur, err := n.Store.GetDeploymentWithApp(ctx, d.DeploymentID)
	if err != nil {
		return d
	}
	return cur
}

func (n *Notifier) deploymentURL(d deploy.Deployment) string {
	return fmt.Sprintf("%s/projects/%s/apps/%s/deployments/%s", n.PanelBaseURL, d.ProjectSlug, d.AppSlug, d.DeploymentID)
}

func (n *Notifier) commitStatus(ctx context.Context, s session, d deploy.Deployment, state, desc string) error {
	if !d.CommitSha.Valid || d.CommitSha.String == "" {
		return nil
	}
	if len(desc) > 140 {
		desc = desc[:140]
	}
	return n.GH.CreateStatus(ctx, s.tok, d.FullName, d.CommitSha.String, github.Status{
		State: state, Context: github.StatusContext(d.AppSlug), TargetURL: n.deploymentURL(d), Description: desc,
	})
}

// ensureDeployment returns the GitHub deployment id, creating and storing it
// on the first call for this deployment.
func (n *Notifier) ensureDeployment(ctx context.Context, s session, d deploy.Deployment) (int64, error) {
	if d.GithubDeploymentID.Valid {
		return d.GithubDeploymentID.Int64, nil
	}
	if !d.CommitSha.Valid || d.CommitSha.String == "" {
		return 0, errors.New("deployment has no commit sha")
	}
	id, err := n.GH.CreateDeployment(ctx, s.tok, d.FullName, github.NewProductionDeployment(d.CommitSha.String, "modulo deployment of "+d.AppSlug))
	if err != nil {
		return 0, err
	}
	if err := n.Store.SetDeploymentGithubID(ctx, db.SetDeploymentGithubIDParams{
		ID: d.DeploymentID, GithubDeploymentID: pgtype.Int8{Int64: id, Valid: true},
	}); err != nil {
		return id, fmt.Errorf("store github deployment id: %w", err)
	}
	return id, nil
}

// handle turns a GitHub error into the call's result: a 403 is logged once
// and swallowed, anything else is returned for the deploy job to log.
func (n *Notifier) handle(op string, err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, github.ErrForbidden):
		n.warnOnce(op)
		return nil
	default:
		return fmt.Errorf("github notify %s: %w", op, err)
	}
}

func (n *Notifier) run(ctx context.Context, d deploy.Deployment, fn func(ctx context.Context, s session, d deploy.Deployment) error) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), callTimeout)
	defer cancel()
	d = n.fresh(ctx, d)
	s, err := n.open(ctx, d)
	if err != nil {
		return err
	}
	defer s.tok.Zero()
	return fn(ctx, s, d)
}

// Deploying posts the pending status and opens the GitHub deployment.
func (n *Notifier) Deploying(ctx context.Context, d deploy.Deployment, url string) error {
	return n.run(ctx, d, func(ctx context.Context, s session, d deploy.Deployment) error {
		serr := n.handle("commit status", n.commitStatus(ctx, s, d, "pending", "Deploying"))
		if !s.deployments {
			return serr
		}
		id, err := n.ensureDeployment(ctx, s, d)
		if err != nil {
			return errors.Join(serr, n.handle("create deployment", err))
		}
		err = n.GH.CreateDeploymentStatus(ctx, s.tok, d.FullName, id, github.DeploymentStatus{
			State: "in_progress", Description: "Deploying", LogURL: n.deploymentURL(d),
		})
		return errors.Join(serr, n.handle("deployment in_progress", err))
	})
}

// Live posts success with the live URL and marks the GitHub deployment success.
func (n *Notifier) Live(ctx context.Context, d deploy.Deployment, url string) error {
	return n.run(ctx, d, func(ctx context.Context, s session, d deploy.Deployment) error {
		serr := n.handle("commit status", n.commitStatus(ctx, s, d, "success", "Live at "+url))
		if !s.deployments {
			return serr
		}
		id, err := n.ensureDeployment(ctx, s, d)
		if err != nil {
			return errors.Join(serr, n.handle("create deployment", err))
		}
		err = n.GH.CreateDeploymentStatus(ctx, s.tok, d.FullName, id, github.DeploymentStatus{
			State: "success", Description: "Live at " + url, EnvironmentURL: url, LogURL: n.deploymentURL(d),
		})
		return errors.Join(serr, n.handle("deployment success", err))
	})
}

// Failed posts failure. Only an existing GitHub deployment gets a failure
// status; a deployment that never started is not created just to fail.
func (n *Notifier) Failed(ctx context.Context, d deploy.Deployment, url, reason string) error {
	return n.run(ctx, d, func(ctx context.Context, s session, d deploy.Deployment) error {
		serr := n.handle("commit status", n.commitStatus(ctx, s, d, "failure", "Deploy failed: "+reason))
		if !s.deployments || !d.GithubDeploymentID.Valid {
			return serr
		}
		err := n.GH.CreateDeploymentStatus(ctx, s.tok, d.FullName, d.GithubDeploymentID.Int64, github.DeploymentStatus{
			State: "failure", Description: truncate("Deploy failed: "+reason, 140), LogURL: n.deploymentURL(d),
		})
		return errors.Join(serr, n.handle("deployment failure", err))
	})
}

// Superseded marks the OLD deployment's GitHub deployment inactive.
func (n *Notifier) Superseded(ctx context.Context, d deploy.Deployment, url string) error {
	return n.run(ctx, d, func(ctx context.Context, s session, d deploy.Deployment) error {
		if !s.deployments || !d.GithubDeploymentID.Valid {
			return nil
		}
		err := n.GH.CreateDeploymentStatus(ctx, s.tok, d.FullName, d.GithubDeploymentID.Int64, github.DeploymentStatus{
			State: "inactive", Description: "Superseded by a newer deployment", LogURL: n.deploymentURL(d),
		})
		return n.handle("deployment inactive", err)
	})
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}
