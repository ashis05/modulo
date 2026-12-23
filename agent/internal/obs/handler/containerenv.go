package handler

import (
	"context"
	"errors"

	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/agent/internal/obs"
	"github.com/ashis05/modulo/agent/internal/obs/redact"
	"github.com/ashis05/modulo/agent/internal/obs/redactload"
)

// currentContainer is the name of the target's current container from the
// database rows ("" when nothing runs now).
func (h *Handler) currentContainer(ctx context.Context, t obs.Target) (string, error) {
	if t.IsDatabase() {
		row, err := h.d.Q.GetObsDatabaseTarget(ctx, db.GetObsDatabaseTargetParams{ID: t.ID, ProjectID: t.ProjectID})
		if err != nil {
			return "", err
		}
		return row.ContainerName.String, nil
	}
	row, err := h.d.Q.GetObsTailTarget(ctx, db.GetObsTailTargetParams{ID: t.ID, ProjectID: t.ProjectID})
	if err != nil {
		return "", err
	}
	return row.ContainerName.String, nil
}

// withContainerValues adds the values the target's current container was started
// with (and its image does not set) to red. No container, or one Docker no longer
// knows, adds nothing: history goes on with the database values. Any other
// failure (the inspect fails, the values are over the size cap) is an error: the
// request fails with redaction_failed and no line is read.
func (h *Handler) withContainerValues(ctx context.Context, t obs.Target, red obs.Redactor) (obs.Redactor, error) {
	if h.Env == nil {
		return red, nil
	}
	r, ok := red.(*redact.Redactor)
	if !ok {
		return nil, errNoRedactor // cannot add to it: refuse rather than guess
	}
	name, err := h.currentContainer(ctx, t)
	if err != nil {
		return nil, err
	}
	if name == "" {
		return red, nil
	}
	out, _, err := redactload.WithContainer(ctx, h.Env, name, r)
	if err != nil {
		return nil, errors.New("redaction values are not available")
	}
	return out, nil
}
