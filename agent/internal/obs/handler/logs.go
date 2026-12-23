package handler

import (
	"context"
	"encoding/json"

	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/agent/internal/obs"
	"github.com/ashis05/modulo/agent/internal/obs/query"
	"github.com/ashis05/modulo/agent/internal/obs/search"
	"github.com/ashis05/modulo/contracts"
)

// runLogs answers a logs_query: history from Loki, redacted, searched in the
// agent. The stream filter is accepted and ignored: Loki has no stdout/stderr
// label, so history lines carry an empty stream (live tail has the real one).
func (h *Handler) runLogs(ctx context.Context, t obs.Target, in contracts.ObsRequestInput) outcome {
	if h.Logs == nil {
		return failed(contracts.ObsErrNotConfigured)
	}
	matcher := search.All()
	if in.Search != "" {
		m, err := search.New(in.Search, in.CaseSensitive)
		if err != nil {
			return failed(contracts.ObsErrBadRequest)
		}
		matcher = m
	}
	switch in.Stream {
	case "", "stdout", "stderr":
	default:
		return failed(contracts.ObsErrBadRequest)
	}
	now := h.Now()
	rng, err := query.ResolveRange(now, in.Range, in.From, in.To, contracts.ObsLogRanges)
	if err != nil {
		return failed(contracts.ObsErrBadRequest)
	}
	var cur *cursor
	if in.Cursor != "" {
		c, err := decodeCursor(in.Cursor)
		if err != nil || c.TS.Before(rng.Start) || !c.TS.Before(rng.End) {
			return failed(contracts.ObsErrBadRequest)
		}
		cur = &c
	}
	// Redaction first: nothing is read from Loki unless every value to hide is known.
	red, err := h.loadRedactor(ctx, t)
	if err != nil {
		return failed(codeRedaction)
	}
	sel, err := h.selection(ctx, t, rng)
	if err != nil {
		return failed(codeInternal)
	}
	if sel.Empty() {
		b, _ := json.Marshal(contracts.ObsLogsResult{Lines: []contracts.ObsLogLine{}, NoContainer: true})
		return outcome{status: obs.StatusDone, body: b}
	}
	// A running container still prints the values it was started with, which an
	// env edit may have changed since: hide those too.
	red, err = h.withContainerValues(ctx, t, red)
	if err != nil {
		return failed(codeRedaction)
	}
	res, err := scan(ctx, scanRequest{
		Store: h.Logs, Sel: sel, Red: red, Matcher: matcher, Range: rng, Cursor: cur,
		Now: h.Now, Limits: h.Limits, Behind: in.Range != "" && cur == nil,
	})
	if err != nil {
		if ctx.Err() != nil {
			return failed(contracts.ObsErrTimeout) // the caller replaces this with cancelled or timeout
		}
		return failed(backendCode(err))
	}
	b, err := json.Marshal(res)
	if err != nil {
		return failed(codeInternal)
	}
	return outcome{status: obs.StatusDone, rows: len(res.Lines), body: b}
}

// loadRedactor loads the target's redactor. A failure, or no redactor at all,
// fails the request: lines are never returned without full redaction.
func (h *Handler) loadRedactor(ctx context.Context, t obs.Target) (obs.Redactor, error) {
	if h.LoadRedactor == nil {
		return nil, errNoRedactor
	}
	r, err := h.LoadRedactor(ctx, t)
	if err != nil || r == nil {
		return nil, errNoRedactor
	}
	return r, nil
}

type fixedError string

func (e fixedError) Error() string { return string(e) }

const errNoRedactor = fixedError("obs handler: no redactor")

// selection builds the container selection for the REAL target from database
// rows, with the "name belongs to someone else" check.
func (h *Handler) selection(ctx context.Context, t obs.Target, rng query.Range) (query.Selection, error) {
	if t.IsDatabase() {
		row, err := h.d.Q.GetObsDatabaseTarget(ctx, db.GetObsDatabaseTargetParams{ID: t.ID, ProjectID: t.ProjectID})
		if err != nil {
			return query.Selection{}, err
		}
		return query.DatabaseSelection(row, rng, func(name string) (bool, error) {
			r, err := h.d.Q.DatabaseContainerNameTaken(ctx, db.DatabaseContainerNameTakenParams{Name: name, ExceptDatabaseID: t.ID})
			return r.Bool, err
		})
	}
	rows, err := h.d.Q.ListAppContainerWindows(ctx, t.ID)
	if err != nil {
		return query.Selection{}, err
	}
	return query.AppSelection(rows, rng, h.Grace, func(name string) (bool, error) {
		r, err := h.d.Q.ContainerNameInUse(ctx, db.ContainerNameInUseParams{Name: name, ExceptAppID: t.ID})
		return r.Bool, err
	})
}
