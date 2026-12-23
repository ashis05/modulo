// Package redactload builds the redactor for one target (an app or a managed
// database) from the database and the agent's key. History queries, the live
// tail and the crash watcher all call it, so every path hides the same values.
//
// It imports no obs handler package, so any of them can import it without a
// cycle. It never logs and its errors never carry a value or a key name.
package redactload

import (
	"context"
	"errors"
	"fmt"

	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/agent/internal/dbmgr"
	"github.com/ashis05/modulo/agent/internal/deps"
	"github.com/ashis05/modulo/agent/internal/dockerx"
	"github.com/ashis05/modulo/agent/internal/obs"
	"github.com/ashis05/modulo/agent/internal/obs/redact"
	"github.com/ashis05/modulo/agent/internal/secrets"
	"github.com/ashis05/modulo/contracts"
	"github.com/google/uuid"
)

// ErrUnavailable means the values to hide could not be loaded or opened. The
// caller must fail the request: lines are never returned without full redaction.
var ErrUnavailable = errors.New("redaction values are not available")

// Store is the part of *db.Queries the loader uses.
type Store interface {
	ObsAppSealedSizes(ctx context.Context, arg db.ObsAppSealedSizesParams) (db.ObsAppSealedSizesRow, error)
	ListSealedForApp(ctx context.Context, arg db.ListSealedForAppParams) ([]db.ListSealedForAppRow, error)
	ListLinksForApp(ctx context.Context, appID uuid.UUID) ([]db.ListLinksForAppRow, error)
	GetDatabase(ctx context.Context, id uuid.UUID) (db.Database, error)
}

// Opener opens a sealed value with the agent's key (*secrets.Service).
type Opener interface {
	OpenSealed(sealed []byte, keyID string) (secrets.Secret, error)
}

// ForTarget loads the redactor for t using the agent's own connection and key.
// It is the function the live tail and the crash watcher call.
func ForTarget(ctx context.Context, d deps.Deps, t obs.Target) (*redact.Redactor, error) {
	if d.Q == nil || d.Secrets == nil {
		return nil, ErrUnavailable
	}
	return Load(ctx, d.Q, d.Secrets, t)
}

// Load builds the redactor for t.
//
// An app: every env value (project and app level, the app's winning) and, for
// each database linked to it, the app password and the connection URL the
// deploy injects. A database: every password it holds (app, read-only,
// read-write, Redis admin) and the connection URL it hands to apps.
//
// Any value that cannot be read or opened fails the load (ErrUnavailable): a
// missing needle is a leak, so there is no "best effort".
func Load(ctx context.Context, st Store, op Opener, t obs.Target) (*redact.Redactor, error) {
	values, err := Values(ctx, st, op, t)
	if err != nil {
		return nil, err
	}
	r, err := redact.BuildContext(ctx, values)
	if err != nil {
		return nil, fmt.Errorf("%w", ErrUnavailable) // over the size limit (or cancelled): no lines without full redaction
	}
	return r, nil
}

// ValuesForTarget is Values with the agent's own connection and key. A tail
// that reloads uses it, so a reload that brings nothing new builds nothing.
func ValuesForTarget(ctx context.Context, d deps.Deps, t obs.Target) ([]string, error) {
	if d.Q == nil || d.Secrets == nil {
		return nil, ErrUnavailable
	}
	return Values(ctx, d.Q, d.Secrets, t)
}

// Values returns the values Load builds its redactor from.
func Values(ctx context.Context, st Store, op Opener, t obs.Target) ([]string, error) {
	var values []string
	var err error
	switch t.Kind {
	case contracts.ObsTargetApp:
		values, err = appValues(ctx, st, op, t)
	case contracts.ObsTargetDatabase:
		values, err = databaseValues(ctx, st, op, t)
	default:
		err = errors.New("unknown target kind")
	}
	if err != nil {
		return nil, fmt.Errorf("%w", ErrUnavailable) // no detail: it could name a key
	}
	return values, nil
}

// sealedOverhead is more than a sealed box adds to a value (48 bytes), so the
// size check before reading never refuses a value the redactor would take.
const sealedOverhead = 256

func appValues(ctx context.Context, st Store, op Opener, t obs.Target) ([]string, error) {
	// Size first, in SQL: nothing is read or opened for an env over the cap.
	sz, err := st.ObsAppSealedSizes(ctx, db.ObsAppSealedSizesParams{
		ProjectID: t.ProjectID, AppID: uuid.NullUUID{UUID: t.ID, Valid: true},
	})
	if err != nil {
		return nil, err
	}
	if int(sz.N) > redact.MaxValues || sz.Bytes > int64(redact.MaxInputBytes)+int64(sz.N)*sealedOverhead {
		return nil, redact.ErrTooLarge
	}
	rows, err := st.ListSealedForApp(ctx, db.ListSealedForAppParams{
		ProjectID: t.ProjectID, AppID: uuid.NullUUID{UUID: t.ID, Valid: true},
	})
	if err != nil {
		return nil, err
	}
	var out []string
	for _, r := range rows {
		v, err := op.OpenSealed(r.SealedValue, r.KeyID)
		if err != nil {
			return nil, err
		}
		out = append(out, v.Value())
	}
	links, err := st.ListLinksForApp(ctx, t.ID)
	if err != nil {
		return nil, err
	}
	for _, l := range links {
		if len(l.SealedPassword) == 0 {
			continue // not created yet: nothing was injected
		}
		pw, err := op.OpenSealed(l.SealedPassword, l.KeyID.String)
		if err != nil {
			return nil, err
		}
		u, err := dbmgr.AppURL(l.Kind, l.Slug, pw.Value())
		if err != nil {
			return nil, err
		}
		out = append(out, pw.Value(), u)
	}
	return out, nil
}

func databaseValues(ctx context.Context, st Store, op Opener, t obs.Target) ([]string, error) {
	row, err := st.GetDatabase(ctx, t.ID)
	if err != nil || row.ProjectID != t.ProjectID {
		return nil, errors.New("database not found")
	}
	var out []string
	open := func(sealed []byte) (string, bool, error) {
		if len(sealed) == 0 {
			return "", false, nil
		}
		v, err := op.OpenSealed(sealed, row.KeyID.String)
		if err != nil {
			return "", false, err
		}
		return v.Value(), true, nil
	}
	// The app password, and the URL built from it.
	pw, ok, err := open(row.SealedPassword)
	if err != nil {
		return nil, err
	}
	if ok {
		u, err := dbmgr.AppURL(row.Kind, row.Slug, pw)
		if err != nil {
			return nil, err
		}
		out = append(out, pw, u)
	}
	for _, sealed := range [][]byte{row.SealedRoPassword, row.SealedRwPassword, row.SealedAdminPassword} {
		v, ok, err := open(sealed)
		if err != nil {
			return nil, err
		}
		if ok {
			out = append(out, v)
		}
	}
	return out, nil
}

// Injected are the variables Modulo sets itself that are not secret: hiding "3000"
// or "0.0.0.0" would mangle every line.
var injected = map[string]bool{"PORT": true, "HOSTNAME": true}

// EnvReader is the part of dockerx the container-values read uses.
type EnvReader interface {
	InspectEnv(ctx context.Context, name string) (dockerx.ContainerEnv, error)
}

// ContainerValues returns the values a RUNNING container was started with that
// its image does not set: after an env edit without a redeploy the container
// still prints the old values, and only it knows them. exists is false when the
// container is gone (not an error); any other failure is an error and the caller
// must fail closed. The values stay in memory, are never logged, and the caller
// adds them to the redactor under its size cap.
func ContainerValues(ctx context.Context, dk EnvReader, name string) (values []string, exists bool, err error) {
	if dk == nil || name == "" {
		return nil, false, ErrUnavailable
	}
	ce, err := dk.InspectEnv(ctx, name)
	if err != nil {
		return nil, false, fmt.Errorf("%w", ErrUnavailable) // no detail
	}
	if !ce.Exists {
		return nil, false, nil
	}
	for _, e := range ce.Env {
		if !injected[e.Key] {
			values = append(values, e.Value)
		}
	}
	return values, true, nil
}

// WithContainer adds a container's own values to r under the redactor's caps.
// A missing container adds nothing (exists false); a failure to read it, or going
// over a cap, is ErrUnavailable.
func WithContainer(ctx context.Context, dk EnvReader, name string, r *redact.Redactor) (out *redact.Redactor, exists bool, err error) {
	vals, exists, err := ContainerValues(ctx, dk, name)
	if err != nil {
		return nil, false, err
	}
	if !exists {
		return r, false, nil
	}
	out, err = r.ExtendContext(ctx, vals)
	if err != nil {
		return nil, true, fmt.Errorf("%w", ErrUnavailable)
	}
	return out, true, nil
}
