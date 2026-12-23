// Package cfaccount is Mode 2 of custom domains:
// a user's own Cloudflare account, connected with a scoped token. The agent
// verifies the token, creates a tunnel in that account, runs a hardened
// cloudflared connector for it, and then adds DNS records and tunnel ingress
// rules for the account's domains. It implements domains.AccountDomains.
//
// Rules that shape the code:
//   - The user's token is sealed by the panel and opened only here, only for
//     the length of one job. It is a config.Secret everywhere (prints as
//     [redacted]) and never reaches a log, an error, a job payload, a label,
//     a command line or the database in the clear.
//   - The tunnel's ingress is rebuilt from the database on every change, never
//     patched in place, so a rule someone added at Cloudflare is overwritten.
//   - Modulo only ever deletes a DNS record by the id it stored, and only
//     adopts one that carries its own marker comment.
//   - A hostname must be inside a zone the token can see and never under
//     APP_DOMAIN (the platform's own names stay out of reach).
package cfaccount

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/ashis05/modulo/agent/internal/runtimenames"
	"log/slog"
	"strings"
	"time"

	"github.com/ashis05/modulo/agent/internal/cloudflare"
	"github.com/ashis05/modulo/agent/internal/config"
	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/agent/internal/dockerx"
	"github.com/ashis05/modulo/agent/internal/queue"
	"github.com/ashis05/modulo/agent/internal/secrets"
	"github.com/ashis05/modulo/contracts"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// OriginService is where every Mode 2 ingress rule sends traffic: Traefik, by
// its alias on modulo_edge (the connector reaches it over modulo_connect). Traefik then routes by Host from dom-<slug>.yml.
const OriginService = "http://traefik:80"

// NotFoundService is the tunnel's last rule.
const NotFoundService = "http_status:404"

// Opener opens a sealed token with the agent's key (secrets.Service.OpenSealed
// adapted by main). It must never include the value in an error.
type Opener func(sealed []byte, keyID string) (config.Secret, error)

// DomainRemover is the part of domains.Service the disconnect needs.
type DomainRemover interface {
	BeginRemove(ctx context.Context, d db.Domain) error
	FinishRemove(ctx context.Context, d db.Domain, actor uuid.NullUUID) error
	Sync(ctx context.Context, appID uuid.UUID) error
}

// RouteSyncer rewrites an app's route file from the database.
type RouteSyncer interface {
	Sync(ctx context.Context, appID uuid.UUID) error
}

// Service holds what the Mode 2 jobs share.
type Service struct {
	Q       *db.Queries
	Docker  dockerx.Docker
	Open    Opener
	Client  func(config.Secret) (cloudflare.API, error)
	Domains DomainRemover
	// Routes writes dom-<slug>.yml from the database (domains.Service.Sync).
	Routes RouteSyncer
	// ConnectorImage is CONNECTOR_IMAGE (name@sha256:...); empty disables Mode 2.
	ConnectorImage string
	// BaseDomain is APP_DOMAIN; hostnames and zones under it are refused.
	BaseDomain string
	// WaitInterval and WaitTimeout bound how long Connect waits for the
	// tunnel to report a connection (defaults 3 s and 90 s).
	WaitInterval time.Duration
	WaitTimeout  time.Duration
	Log          *slog.Logger
}

var _ interface {
	Add(context.Context, db.Job, db.Domain) error
	Remove(context.Context, db.Domain) error
} = (*Service)(nil)

func (s *Service) log() *slog.Logger {
	if s.Log != nil {
		return s.Log
	}
	return slog.Default()
}

// ConnectorName is the container name for an account.
func ConnectorName(id uuid.UUID) string { return runtimenames.Get().ConnectorPrefix + id.String()[:8] }

// TunnelName is the tunnel Modulo creates for a project.
func TunnelName(projectSlug string) string { return runtimenames.Get().TunnelPrefix + projectSlug }

// message trims an error for storage and display. The Cloudflare client and
// the opener never put a token in an error, so this only bounds the length.
func message(err error) string {
	m := strings.TrimSpace(err.Error())
	if len(m) > 300 {
		m = m[:300] + "..."
	}
	return m
}

func lastAttempt(job db.Job) bool { return job.MaxAttempts > 0 && job.Attempts >= job.MaxAttempts }

func permanentIf(dbErr, reason error) error {
	if dbErr != nil {
		return dbErr
	}
	return queue.Permanent(reason)
}

// token opens an account's sealed token and returns a client bound to it.
func (s *Service) token(ctx context.Context, id uuid.UUID) (cloudflare.API, error) {
	row, err := s.Q.GetCfAccountSealed(ctx, id)
	if err != nil {
		return nil, fmt.Errorf("load the sealed token: %w", err)
	}
	if s.Open == nil {
		return nil, errors.New("the agent key is not available")
	}
	tok, err := s.Open(row.SealedApiToken, row.KeyID)
	if err != nil {
		return nil, err
	}
	if s.Client == nil {
		return nil, config.ErrCloudflareNotConfigured
	}
	return s.Client(tok)
}

func (s *Service) loadAccount(ctx context.Context, payload []byte) (db.GetCfAccountRow, bool, error) {
	var p contracts.CfAccountPayload
	if err := json.Unmarshal(payload, &p); err != nil {
		return db.GetCfAccountRow{}, false, fmt.Errorf("bad account payload: %w", err)
	}
	id, err := uuid.Parse(p.CfAccountID)
	if err != nil {
		return db.GetCfAccountRow{}, false, fmt.Errorf("bad account id in payload: %w", err)
	}
	a, err := s.Q.GetCfAccount(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return db.GetCfAccountRow{}, false, nil
	}
	if err != nil {
		return db.GetCfAccountRow{}, false, fmt.Errorf("load account: %w", err)
	}
	return a, true, nil
}

func (s *Service) auditAccount(ctx context.Context, a db.GetCfAccountRow, actor uuid.NullUUID, action string, extra map[string]string) {
	if !actor.Valid {
		actor = a.CreatedBy
	}
	meta := map[string]string{"account": a.Name}
	for k, v := range extra {
		meta[k] = v
	}
	b, _ := json.Marshal(meta)
	err := s.Q.InsertAudit(ctx, db.InsertAuditParams{
		ActorID: actor, ProjectID: uuid.NullUUID{UUID: a.ProjectID, Valid: true},
		Action: action, Target: textOf(a.Name), Metadata: b,
	})
	if err != nil {
		s.log().Error("cloudflare account audit entry failed", "action", action, "account_id", a.ID, "err", err)
	}
}

// BuildIngress is the tunnel configuration for a set of hostnames: exact names
// first, then wildcards (cloudflared uses the first rule that matches), each
// to Traefik, and the 404 rule last. Nothing else is ever sent.
func BuildIngress(hostnames []string) cloudflare.TunnelConfig {
	var exact, wild []string
	for _, h := range hostnames {
		if strings.HasPrefix(h, "*.") {
			wild = append(wild, h)
		} else {
			exact = append(exact, h)
		}
	}
	cfg := cloudflare.TunnelConfig{Ingress: []cloudflare.IngressRule{}}
	for _, h := range append(exact, wild...) {
		cfg.Ingress = append(cfg.Ingress, cloudflare.IngressRule{Hostname: h, Service: OriginService})
	}
	cfg.Ingress = append(cfg.Ingress, cloudflare.IngressRule{Service: NotFoundService})
	return cfg
}

// putIngress rebuilds the account tunnel's ingress from the database: the
// account's active domains plus `include` (the one being added, or uuid.Nil).
func (s *Service) putIngress(ctx context.Context, api cloudflare.API, cfAccountID uuid.UUID, accountID, tunnelID string, include uuid.UUID) error {
	hosts, err := s.Q.ListTunnelDomains(ctx, db.ListTunnelDomainsParams{CfAccountID: uuid.NullUUID{UUID: cfAccountID, Valid: true}, IncludeID: include})
	if err != nil {
		return fmt.Errorf("list the account's domains: %w", err)
	}
	if err := api.PutTunnelConfig(ctx, accountID, tunnelID, BuildIngress(hosts)); err != nil {
		return fmt.Errorf("update the tunnel's routes: %w", err)
	}
	return nil
}

// insideBase reports whether a name is the platform domain or under it.
func (s *Service) insideBase(name string) bool {
	base := strings.ToLower(strings.TrimSuffix(s.BaseDomain, "."))
	name = strings.TrimPrefix(strings.ToLower(name), "*.")
	return base != "" && (name == base || strings.HasSuffix(name, "."+base))
}

// tokenUnusable is true when the saved token cannot be used at all (sealed with
// a lost key, or damaged), as opposed to a transient failure while loading it.
func tokenUnusable(err error) bool {
	return errors.Is(err, secrets.ErrWrongKey) || errors.Is(err, secrets.ErrCannotOpen)
}
