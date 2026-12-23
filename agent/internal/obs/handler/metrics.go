package handler

import (
	"context"
	"encoding/json"
	"time"

	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/agent/internal/obs"
	"github.com/ashis05/modulo/agent/internal/obs/query"
	"github.com/ashis05/modulo/contracts"
	"github.com/google/uuid"
)

// runMetrics answers a metrics_query: one series per metric, summed across the
// target's containers by name, every sample re-checked against the windows.
func (h *Handler) runMetrics(ctx context.Context, t obs.Target, in contracts.ObsRequestInput) outcome {
	if h.Metrics == nil {
		return failed(contracts.ObsErrNotConfigured)
	}
	if in.Range == "" || in.From != "" || in.To != "" {
		return failed(contracts.ObsErrBadRequest)
	}
	rng, err := query.ResolveRange(h.Now(), in.Range, "", "", contracts.ObsMetricRanges)
	if err != nil {
		return failed(contracts.ObsErrBadRequest)
	}
	sel, err := h.selection(ctx, t, rng)
	if err != nil {
		return failed(codeInternal)
	}
	step := query.Step(rng)
	res := contracts.ObsMetricsResult{Start: rng.Start.Unix(), Step: int(step / time.Second), Series: []contracts.ObsSeries{}}
	if sel.Empty() {
		res.NoContainer = true
		b, _ := json.Marshal(res)
		return outcome{status: obs.StatusDone, body: b}
	}
	plan, err := query.MetricQueries(sel, rng)
	if err != nil {
		return failed(codeInternal)
	}
	for _, spec := range plan.Specs {
		series, err := h.Metrics.QueryRange(ctx, spec.Query)
		if err != nil {
			if ctx.Err() != nil {
				return failed(contracts.ObsErrTimeout) // the caller replaces this with cancelled or timeout
			}
			if backendCode(err) == contracts.ObsErrBackendUnavailable {
				// Prometheus is down: a normal answer the graph can show, not a failure.
				// (Other codes, such as busy or too_large, stay failures.)
				b, _ := json.Marshal(contracts.ObsMetricsResult{
					Start: rng.Start.Unix(), Step: int(step / time.Second), Series: []contracts.ObsSeries{}, Unavailable: true,
				})
				return outcome{status: obs.StatusDone, body: b}
			}
			return failed(backendCode(err))
		}
		pts := query.CombineSeries(series, plan.Windows, spec.Agg)
		s := contracts.ObsSeries{Name: spec.Name, Unit: spec.Unit, Points: query.ToGrid(pts, plan.Start, plan.End, plan.Step)}
		for _, p := range s.Points {
			if p == nil {
				continue
			}
			v := *p
			s.Now = &v
			if s.Peak == nil || v > *s.Peak {
				s.Peak = &v
			}
		}
		if spec.LimitExpr != "" {
			// A limit that cannot be read is simply absent, never a failure of the graph.
			if ls, err := h.Metrics.Query(ctx, spec.LimitExpr, plan.End); err == nil {
				if lp := query.CombineSeries(ls, plan.Windows, query.AggMax); len(lp) > 0 {
					v := lp[len(lp)-1].V
					for _, p := range lp {
						if p.V > v {
							v = p.V
						}
					}
					s.Limit = &v
				}
			} else if ctx.Err() != nil {
				return failed(contracts.ObsErrTimeout)
			}
		}
		res.Series = append(res.Series, s)
	}
	res.Marks = h.marks(ctx, t, rng)
	b, err := json.Marshal(res)
	if err != nil {
		return failed(codeInternal)
	}
	return outcome{status: obs.StatusDone, rows: len(res.Series), body: b}
}

// marks are the deployment and crash markers inside the range, from the
// database. Best effort: a failed read just leaves the graph without markers.
func (h *Handler) marks(ctx context.Context, t obs.Target, rng query.Range) []contracts.ObsMark {
	var out []contracts.ObsMark
	if !t.IsDatabase() {
		rows, err := h.d.Q.ListDeploymentLiveMarks(ctx, db.ListDeploymentLiveMarksParams{AppID: t.ID, Since: rng.Start, Until: rng.End})
		if err == nil {
			for _, r := range rows {
				if r.LiveAt != nil {
					out = append(out, contracts.ObsMark{TS: r.LiveAt.UTC().Format(time.RFC3339Nano), Kind: "deploy", Deployment: short(r.ID)})
				}
			}
		}
	}
	p := db.ListRuntimeEventMarksParams{Since: rng.Start, Until: rng.End}
	if t.IsDatabase() {
		p.DatabaseID = uuid.NullUUID{UUID: t.ID, Valid: true}
	} else {
		p.AppID = uuid.NullUUID{UUID: t.ID, Valid: true}
	}
	if rows, err := h.d.Q.ListRuntimeEventMarks(ctx, p); err == nil {
		for _, r := range rows {
			m := contracts.ObsMark{TS: r.OccurredAt.UTC().Format(time.RFC3339Nano), Kind: "crash", Text: r.Kind}
			if r.DeploymentID.Valid {
				m.Deployment = short(r.DeploymentID.UUID)
			}
			out = append(out, m)
		}
	}
	return out
}

func short(id uuid.UUID) string {
	s := id.String()
	return s[len(s)-8:]
}
