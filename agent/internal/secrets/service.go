package secrets

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"sort"
	"strings"

	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// KeyName is the platform_keys row the panel reads.
const KeyName = "agent-secrets"

// Store is the slice of the database the service needs.
type Store interface {
	GetPlatformKey(ctx context.Context, name string) (db.PlatformKey, error)
	UpsertPlatformKey(ctx context.Context, arg db.UpsertPlatformKeyParams) error
	ListSealedForApp(ctx context.Context, arg db.ListSealedForAppParams) ([]db.ListSealedForAppRow, error)
}

// EnvCounter says whether any env var rows exist (a key swap strands them).
type EnvCounter interface {
	HasEnvVars(ctx context.Context) (bool, error)
}

// Querier is the part of a pgx pool PoolCounter needs.
type Querier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// PoolCounter checks env_vars with a plain query.
type PoolCounter struct{ Pool Querier }

// HasEnvVars implements EnvCounter.
func (p PoolCounter) HasEnvVars(ctx context.Context) (bool, error) {
	var has bool
	err := p.Pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM env_vars)`).Scan(&has)
	return has, err
}

// Service opens env var values with the agent's key.
type Service struct {
	keys  *Keypair
	store Store
	log   *slog.Logger
}

// NewService wraps an existing keypair (used by tests and by Init).
func NewService(k *Keypair, s Store, log *slog.Logger) *Service {
	return &Service{keys: k, store: s, log: log}
}

// KeyID is the id stored next to every sealed value.
func (s *Service) KeyID() string { return s.keys.KeyID }

// Init loads or creates the keypair in keysDir and publishes the public half
// in platform_keys. If the stored public key differs from the one on disk
// (the volume was replaced), it refuses to overwrite it while env var rows
// exist, unless MODULO_ROTATE_KEY=1: those rows were sealed with the old key
// and can no longer be opened, so the values must be entered again. The
// service is returned either way so the agent keeps running; deploys with
// stranded values fail with a clear message.
func Init(ctx context.Context, keysDir string, store Store, count EnvCounter, log *slog.Logger) (*Service, error) {
	k, err := LoadOrCreate(keysDir)
	if err != nil {
		return nil, err
	}
	svc := NewService(k, store, log)

	stored, err := store.GetPlatformKey(ctx, KeyName)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		// First start.
	case err != nil:
		return nil, fmt.Errorf("read platform key: %w", err)
	case bytes.Equal(stored.PublicKey, k.pub[:]):
		log.Info("agent key published", "key_id", k.KeyID)
		return svc, nil
	default:
		has, err := count.HasEnvVars(ctx)
		if err != nil {
			return nil, fmt.Errorf("check env vars: %w", err)
		}
		if has && os.Getenv("MODULO_ROTATE_KEY") != "1" {
			log.Error("the agent key on disk differs from the published key, and env vars sealed with the old key exist; "+
				"NOT replacing the published key. Those values cannot be opened. Restore the keys volume, "+
				"or set MODULO_ROTATE_KEY=1 and enter the values again",
				"disk_key_id", k.KeyID, "published_key_id", stored.KeyID)
			return svc, nil
		}
		log.Warn("replacing the published agent key; env vars sealed with the old key must be entered again",
			"old_key_id", stored.KeyID, "new_key_id", k.KeyID)
	}
	if err := store.UpsertPlatformKey(ctx, db.UpsertPlatformKeyParams{
		Name: KeyName, KeyID: k.KeyID, PublicKey: k.Public(),
	}); err != nil {
		return nil, fmt.Errorf("publish agent key: %w", err)
	}
	log.Info("agent key published", "key_id", k.KeyID)
	return svc, nil
}

// OpenSealed opens one sealed value (a connected Cloudflare account's token)
// with the agent's key. keyID is the key id stored next to the value; a value
// sealed with another key cannot be opened and the error says so without
// echoing anything. The result prints as [redacted].
func (s *Service) OpenSealed(sealed []byte, keyID string) (Secret, error) {
	if keyID != "" && keyID != s.keys.KeyID {
		return Secret{}, ErrWrongKey
	}
	plain, err := s.keys.Open(sealed)
	if err != nil {
		return Secret{}, ErrCannotOpen
	}
	return NewSecret(string(plain)), nil
}

// SealOwn seals plain to the agent's own public key and returns the box with
// the key id to store next to it (database passwords the agent generates, 6.7).
// Only the agent can open the result, so no panel, log or job payload ever
// holds the plaintext. Seal in keys.go stays "tests only" (it takes any key).
func (s *Service) SealOwn(plain []byte) (sealed []byte, keyID string, err error) {
	sealed, err = Seal(s.keys.Public(), plain)
	if err != nil {
		return nil, "", fmt.Errorf("seal with the agent key: %w", err)
	}
	return sealed, s.keys.KeyID, nil
}

// ErrWrongKey and ErrCannotOpen are what OpenSealed returns. Neither carries the value.
var (
	ErrWrongKey   = errors.New("the value was sealed with a different agent key")
	ErrCannotOpen = errors.New("the sealed value could not be opened")
)

// OpenError is a stored value that could not be opened. It names the key only.
type OpenError struct{ Key string }

func (e *OpenError) Error() string {
	return fmt.Sprintf("could not open the value of %s: set it again", e.Key)
}

// LoadEnv returns the merged, opened env for an app: project-level values
// plus app-level ones, the app's value winning. A value that fails to open
// fails the call with a message naming the key only.
//
// The deploy job calls this, then passes the result to the
// container spec and to NewRedactor.
func (s *Service) LoadEnv(ctx context.Context, projectID, appID uuid.UUID) (map[string]Secret, error) {
	rows, err := s.store.ListSealedForApp(ctx, db.ListSealedForAppParams{
		ProjectID: projectID,
		AppID:     uuid.NullUUID{UUID: appID, Valid: true},
	})
	if err != nil {
		return nil, fmt.Errorf("load env vars: %w", err)
	}
	out := make(map[string]Secret, len(rows))
	for _, r := range rows {
		plain, err := s.keys.Open(r.SealedValue)
		if err != nil {
			// Shown to the user in the deploy log: the key name, never the value.
			return nil, &OpenError{Key: r.Key}
		}
		out[r.Key] = NewSecret(string(plain))
	}
	return out, nil
}

// minRedactLen: shorter values (like "1" or "on") would mangle every log
// line, so they are not scrubbed by value.
const minRedactLen = 4

// Redactor hides opened values in text. Build one per deploy from LoadEnv's
// result and run every deploy log line (and health-check error) through it.
type Redactor struct{ r *strings.Replacer }

// NewRedactor builds a redactor for the given values.
func NewRedactor(env map[string]Secret) *Redactor {
	var vals []string
	for _, v := range env {
		if len(v.v) >= minRedactLen {
			vals = append(vals, v.v)
		}
	}
	if len(vals) == 0 {
		return &Redactor{}
	}
	// Longest first, so a value that is a prefix of another can't leave the
	// longer one half visible.
	sort.Slice(vals, func(i, j int) bool { return len(vals[i]) > len(vals[j]) })
	pairs := make([]string, 0, 2*len(vals))
	for _, v := range vals {
		pairs = append(pairs, v, "[redacted]")
	}
	return &Redactor{r: strings.NewReplacer(pairs...)}
}

// Redact replaces every known value in s.
func (r *Redactor) Redact(s string) string {
	if r == nil || r.r == nil {
		return s
	}
	return r.r.Replace(s)
}
