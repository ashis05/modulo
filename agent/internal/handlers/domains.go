package handlers

import (
	"context"
	"errors"
	"fmt"
	"github.com/ashis05/modulo/agent/internal/snapshot"
	"log/slog"
	"os"

	"github.com/ashis05/modulo/agent/internal/appdelete"
	"github.com/ashis05/modulo/agent/internal/cfaccount"
	"github.com/ashis05/modulo/agent/internal/cloudflare"
	"github.com/ashis05/modulo/agent/internal/config"
	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/agent/internal/deploy"
	"github.com/ashis05/modulo/agent/internal/deps"
	"github.com/ashis05/modulo/agent/internal/domains"
	"github.com/ashis05/modulo/agent/internal/queue"
	"github.com/ashis05/modulo/agent/internal/routes"
	"github.com/ashis05/modulo/agent/internal/secrets"
)

// PlatformCloudflare builds the Cloudflare client for a token. main sets it to
// cloudflare.NewFactory; tests set a fake. While it is nil every Mode 1 job
// ends with "Cloudflare is not configured". Mode 2 uses it with the account's
// own opened token.
var PlatformCloudflare cloudflare.Factory

// newDomainService wires the Mode 1 domain jobs. It never fails: a bad
// APP_DOMAIN or a missing token makes the jobs fail with a clear message and
// leaves every app route as it is.
func newDomainService(d deps.Deps) *domains.Service {
	log := d.Log
	if log == nil {
		log = slog.Default()
	}
	var router routes.DomainRouter
	w, err := routes.NewDomains(d.Config.TraefikRoutesDir, d.Config.AppDomain, d.Config.AppHostTemplate)
	if err != nil {
		log.Error("domain route writer unavailable", "err", err)
		router = brokenDomainRouter{err: err}
	} else {
		router = w
	}
	cfg := d.Config
	return &domains.Service{
		Q: d.Q, Router: router, Log: log,
		ZoneID: cfg.CFZoneID, BaseDomain: cfg.AppDomain,
		API: func() (cloudflare.API, error) {
			// The file is read on every job, so a token installed, rotated or
			// deleted after the agent started needs no restart. The startup
			// value is only a fallback when the file cannot be read.
			token := cfg.CFAPIToken
			if cfg.CFAPITokenFile != "" {
				t, err := config.ReadOptionalSecretFile(os.ReadFile, cfg.CFAPITokenFile)
				switch {
				case err == nil:
					token = t
				case !token.IsSet():
					return nil, fmt.Errorf("read the Cloudflare token file: %w", err)
				}
			}
			if !token.IsSet() || cfg.CFZoneID == "" || PlatformCloudflare == nil {
				return nil, config.ErrCloudflareNotConfigured
			}
			return PlatformCloudflare(token), nil
		},
	}
}

// newCfAccounts wires Mode 2 (connected Cloudflare accounts) into the domain
// service: it becomes the Account half of domain_add and domain_remove.
func newCfAccounts(d deps.Deps, svc *domains.Service) *cfaccount.Service {
	log := d.Log
	if log == nil {
		log = slog.Default()
	}
	cs := &cfaccount.Service{
		Q: d.Q, Docker: d.Docker, Domains: svc, Routes: svc,
		ConnectorImage: d.Config.ConnectorImage, BaseDomain: d.Config.AppDomain, Log: log,
		Client: func(tok config.Secret) (cloudflare.API, error) {
			if PlatformCloudflare == nil {
				return nil, config.ErrCloudflareNotConfigured
			}
			return PlatformCloudflare(tok), nil
		},
		Open: func(sealed []byte, keyID string) (config.Secret, error) {
			if d.Secrets == nil {
				return config.Secret{}, secrets.ErrCannotOpen
			}
			s, err := d.Secrets.OpenSealed(sealed, keyID)
			if err != nil {
				return config.Secret{}, err
			}
			return config.NewSecret(s.Value()), nil
		},
	}
	svc.Account = cs
	return cs
}

// newAppDelete is the delete_app handler with the custom-domain cleanup attached.
func newAppDelete(d deps.Deps, router deploy.Router, n deploy.Notifier, svc *domains.Service) *appdelete.Handler {
	h := appdelete.New(d, d.Docker, router, n)
	h.Domains = svc
	h.Snapshots = snapshot.New(d)
	return h
}

// ReconcileHook is one repair that runs after the deploy reconcile. A hook
// never fails the job: Docker problems, domain problems and database problems
// are independent, so each is logged and only the deploy part decides the result.
type ReconcileHook struct {
	Name string
	Run  func(ctx context.Context) error
}

// withReconcileHooks runs the hooks, in order, after the deploy reconcile.
// The hooks themselves live in their own packages.
func withReconcileHooks(deployReconcile queue.Handler, log *slog.Logger, hooks ...ReconcileHook) queue.Handler {
	if log == nil {
		log = slog.Default()
	}
	return func(ctx context.Context, job db.Job) error {
		err := deployReconcile(ctx, job)
		for _, h := range hooks {
			if herr := h.Run(ctx); herr != nil && !errors.Is(herr, context.Canceled) {
				log.Warn("reconcile: "+h.Name+" repair had problems", "err", herr)
			}
		}
		return err
	}
}

// brokenDomainRouter fails every call with the error that stopped the real one.
type brokenDomainRouter struct{ err error }

func (b brokenDomainRouter) WriteDomains(context.Context, string, []routes.Host) error { return b.err }
func (b brokenDomainRouter) WriteDomainRoutes(context.Context, string, []routes.Host, string) error {
	return b.err
}
func (b brokenDomainRouter) RemoveDomains(context.Context, string) error       { return b.err }
func (b brokenDomainRouter) ListDomainFiles(context.Context) ([]string, error) { return nil, b.err }
