// Package obs is the agent's side of observability: history and metric
// queries, the live tail, crash records and platform samples. The panel never
// talks to Loki, Prometheus or Docker; it writes obs_requests rows and the agent
// answers with bodies sealed to a per-request key.
//
// This file holds only the interfaces between the packages: the data shapes, the
// Loki and Prometheus interfaces, the sealer and the redactor. Everything that
// touches user text follows three rules:
//
//  1. Raw lines (RawLine.Text) are secrets until redacted. Never log them, never
//     put them in an error, never measure a size, count or cursor from them that
//     a result then reveals (the search oracle).
//  2. A selector comes only from database rows (Window), never from a request.
//  3. The search text never reaches Loki; the agent matches it over redacted lines.
package obs

import (
	"context"
	"time"

	"github.com/ashis05/modulo/contracts"
	"github.com/google/uuid"
)

// Target is what a request is about. Exactly one of an app or a database; the
// project is checked against the row (never taken from the request).
type Target struct {
	Kind      contracts.ObsTarget
	ID        uuid.UUID // the app's or the database's id
	ProjectID uuid.UUID
}

// IsDatabase reports whether the target is a managed database. Authorisation
// depends on it (authz.ObsAction).
func (t Target) IsDatabase() bool { return t.Kind == contracts.ObsTargetDatabase }

// Window is one container's life, built from database rows only. End is the zero
// time for a container that may still run. For apps the end of a superseded,
// failed or cancelled deployment is finished_at + DEPLOY_GRACE + a stop budget:
// finished_at is the cutover (or the failure), NOT the container's stop.
type Window struct {
	Container  string // deployments.container_name, or databases.container_name
	Deployment string // short id (last 8 hex of the deployment id); empty for databases
	Start      time.Time
	End        time.Time
}

// Contains reports whether t is inside the window.
func (w Window) Contains(t time.Time) bool {
	return !t.Before(w.Start) && (w.End.IsZero() || !t.After(w.End))
}

// RawLine is one entry as Loki (or Docker) returned it. Text is NOT redacted.
type RawLine struct {
	TS        time.Time
	Container string // Loki's container label; the real value, never trusted from the text
	Stream    string // stdout | stderr
	Text      string
}

// LogQuery is one Loki range query. Selector is built by obs/query from Windows
// and contains no user text at all (not even the search: see the package doc).
type LogQuery struct {
	Selector string
	Start    time.Time // inclusive
	End      time.Time // exclusive, as in Loki
	Limit    int       // at most 5000
	Backward bool      // newest first
}

// LogStore is Loki.
type LogStore interface {
	// Query returns at most Limit entries in time order (newest first when
	// Backward). Errors carry a fixed code, never the backend's text or the query.
	Query(ctx context.Context, q LogQuery) ([]RawLine, error)
	// Ready reports whether the backend answers (for the health note only).
	Ready(ctx context.Context) error
}

// MetricQuery is one PromQL range query, built by obs/query from names that come
// from the database.
type MetricQuery struct {
	Expr  string
	Start time.Time
	End   time.Time
	Step  time.Duration
}

// MetricPoint is one sample. A missing sample is simply absent (a gap).
type MetricPoint struct {
	T time.Time
	V float64
}

// MetricSeries is one result series.
type MetricSeries struct {
	Labels map[string]string
	Points []MetricPoint
}

// MetricStore is Prometheus.
type MetricStore interface {
	QueryRange(ctx context.Context, q MetricQuery) ([]MetricSeries, error)
	// Query is an instant query at time at (limits, "now").
	Query(ctx context.Context, expr string, at time.Time) ([]MetricSeries, error)
	Ready(ctx context.Context) error
}

// Sealer opens a request's sealed input and seals every answer. The real one
// wraps the agent's key (secrets.Service) and secrets.Seal.
type Sealer interface {
	// OpenInput opens obs_requests.sealed_input with the agent's private key.
	OpenInput(sealed []byte, keyID string) ([]byte, error)
	// SealTo seals plain to the request's public result key (32 bytes).
	SealTo(publicKey []byte, plain []byte) ([]byte, error)
}

// Redactor hides secrets in one log line. The real one (obs/redact)
// replaces each env value and linked-database password of 4 or more characters
// (multi-line values line by line) and then runs logsink.RedactTokens.
// Search matching, caps and cursors all work on its OUTPUT only.
type Redactor interface {
	Redact(line string) string
}

// Terminal states of a request that the handlers write with FinishObsRequest.
const (
	StatusDone      = string(contracts.ObsRequestDone)
	StatusFailed    = string(contracts.ObsRequestFailed)
	StatusRefused   = string(contracts.ObsRequestRefused)
	StatusCancelled = string(contracts.ObsRequestCancelled)
	StatusEnded     = string(contracts.ObsRequestEnded)
)
