package handlers

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"

	"github.com/ashis05/modulo/agent/internal/cratemgr"
	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/agent/internal/dbmgr"
	"github.com/ashis05/modulo/agent/internal/deploy"
	"github.com/ashis05/modulo/agent/internal/deps"
	"github.com/ashis05/modulo/agent/internal/ghnotify"
	"github.com/ashis05/modulo/agent/internal/routes"
	"github.com/ashis05/modulo/agent/internal/secrets"
	"github.com/ashis05/modulo/agent/internal/snapshot"
	"github.com/google/uuid"
)

// newDeployRuntime wires the deploy and reconcile jobs: the Docker client, the
// Traefik route writer, the GitHub notifier (status and Deployments API) and
// the sealed-box env loader.
func newDeployRuntime(d deps.Deps) (*deploy.Runtime, deploy.Router, deploy.Notifier) {
	var router deploy.Router
	w, err := routes.New(d.Config.TraefikRoutesDir, d.Config.AppDomain, d.Config.AppHostTemplate)
	if err != nil {
		// A bad APP_DOMAIN must not take the agent down; deploys fail loudly instead.
		logger := d.Log
		if logger == nil {
			logger = slog.Default()
		}
		logger.Error("route writer unavailable", "err", err)
		router = brokenRouter{err: err}
	} else {
		router = w
	}
	log := d.Log
	if log == nil {
		log = slog.Default()
	}
	var notifier deploy.Notifier = deploy.NopNotifier{}
	// The real client also has the Deployments API; a test double may not.
	if gh, ok := d.GitHub.(ghnotify.GitHub); ok {
		notifier = &ghnotify.Notifier{Store: d.Q, GH: gh, PanelBaseURL: d.Config.PanelBaseURL, Log: log}
	}
	var env deploy.EnvLoader = deploy.NopEnv{}
	if d.Secrets != nil {
		env = sealedEnv{q: d.Q, sec: d.Secrets, overlay: func(ctx context.Context, appID uuid.UUID) (map[string]string, []string, error) {
			return overlayAll(ctx, d, appID)
		}}
	}
	return deploy.NewRuntime(d, deploy.Ports{
		Docker:   d.Docker, // nil in tests that never deploy: deploy jobs then fail permanently
		Router:   router,
		Notifier: notifier,
		Env:      env,
		// A snapshot of every linked database before the release command.
		PreRelease: preRelease(d.Q, snapshot.New(d)),
	}), router, notifier
}

// overlayAll merges every link overlay of an app: database links and crate
// links. The two never share a variable name (triggers keep them apart), and
// every value to redact from either comes back.
func overlayAll(ctx context.Context, d deps.Deps, appID uuid.UUID) (map[string]string, []string, error) {
	env, sec, err := dbmgr.Overlay(ctx, d, appID)
	if err != nil {
		return nil, nil, err
	}
	cenv, csec, err := cratemgr.Overlay(ctx, d, appID)
	if err != nil {
		return nil, nil, err
	}
	if len(cenv) == 0 {
		return env, sec, nil
	}
	if env == nil {
		env = make(map[string]string, len(cenv))
	}
	for k, v := range cenv {
		env[k] = v
	}
	return env, append(sec, csec...), nil
}

// appLookup finds the project an app belongs to.
type appLookup interface {
	GetApp(ctx context.Context, id uuid.UUID) (db.GetAppRow, error)
}

// envOpener is the part of secrets.Service the adapter uses.
type envOpener interface {
	LoadEnv(ctx context.Context, projectID, appID uuid.UUID) (map[string]secrets.Secret, error)
}

// sealedEnv adapts secrets.Service to deploy.EnvLoader.
type sealedEnv struct {
	q   appLookup
	sec envOpener
	// overlay adds the database links; nil means none (tests).
	overlay func(ctx context.Context, appID uuid.UUID) (map[string]string, []string, error)
}

func (e sealedEnv) LoadEnv(ctx context.Context, appID uuid.UUID) (map[string]string, error) {
	env, _, _, err := e.LoadEnvOverlay(ctx, appID)
	return env, err
}

// LoadEnvOverlay is LoadEnv plus the database links (6.10): project variables,
// app variables, database links, in that order (the deploy then sets PORT and
// HOSTNAME). It also returns the values to redact and the notes to print.
func (e sealedEnv) LoadEnvOverlay(ctx context.Context, appID uuid.UUID) (map[string]string, []string, []string, error) {
	app, err := e.q.GetApp(ctx, appID)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("find app project: %w", err)
	}
	vals, err := e.sec.LoadEnv(ctx, app.ProjectID, appID)
	if err != nil {
		var oe *secrets.OpenError
		if errors.As(err, &oe) {
			return nil, nil, nil, &deploy.EnvValueError{Key: oe.Key}
		}
		return nil, nil, nil, err
	}
	out := make(map[string]string, len(vals))
	for k, v := range vals {
		out[k] = v.Value()
	}
	if e.overlay == nil {
		return out, nil, nil, nil
	}
	linked, sec, err := e.overlay(ctx, appID)
	if err != nil {
		return nil, nil, nil, err
	}
	var notes []string
	for k, v := range linked {
		if _, clash := out[k]; clash {
			notes = append(notes, fmt.Sprintf("env %s is replaced by a database link", k))
		}
		out[k] = v
	}
	sort.Strings(notes)
	return out, sec, notes, nil
}

// brokenRouter fails every call with the error that stopped the real one.
type brokenRouter struct{ err error }

func (b brokenRouter) Write(context.Context, string, string, int) error { return b.err }
func (b brokenRouter) Remove(context.Context, string) error             { return b.err }
func (b brokenRouter) List(context.Context) ([]deploy.Route, error)     { return nil, b.err }
