package query

import (
	"fmt"
	"math"
	"sort"
	"time"

	"github.com/ashis05/modulo/agent/internal/obs"
	"github.com/ashis05/modulo/contracts"
)

// Agg says how the per-container series of one metric combine into one line.
type Agg string

const (
	AggSum Agg = "sum" // CPU, memory, network: a deploy briefly runs two containers
	AggMax Agg = "max" // limits: the current container's limit, never a sum
)

const (
	scrapeInterval = 30 * time.Second
	minRateWindow  = 90 * time.Second
)

// MetricSpec is one line of the metrics screen.
type MetricSpec struct {
	Name  string // cpu | memory | net_in | net_out
	Unit  string // cores | bytes | bytes_per_second
	Query obs.MetricQuery
	Agg   Agg
	// LimitExpr is an INSTANT expression at the range's end ("" when the metric
	// has no limit line); combine its result with AggMax.
	LimitExpr string
}

// MetricPlan is every query for one target. Each query groups BY container name
// (not a plain sum) so that CombineSeries can re-check every sample against the
// target's names and windows before adding them up.
type MetricPlan struct {
	Start, End time.Time
	Step       time.Duration
	Specs      []MetricSpec
	Names      []string
	Windows    []obs.Window
}

// Step picks the query step: a multiple of the 30 s scrape interval with at
// most contracts.ObsMaxPointsAtMax points over the range.
func Step(rng Range) time.Duration {
	span := rng.End.Sub(rng.Start)
	step := scrapeInterval
	for int(span/step)+1 > contracts.ObsMaxPointsAtMax {
		step += scrapeInterval
	}
	return step
}

// MetricQueries builds the PromQL for a selection (from AppSelection or
// DatabaseSelection, so its names are already validated). Names are the only
// variable part, and each is re-validated here. An empty selection is an error:
// the caller returns no_container instead.
func MetricQueries(sel Selection, rng Range) (MetricPlan, error) {
	if !rng.valid() {
		return MetricPlan{}, ErrBadRange
	}
	if sel.Empty() || len(sel.Names) == 0 || len(sel.Names) > MaxAppWindows {
		return MetricPlan{}, ErrBadName
	}
	re := ""
	for i, n := range sel.Names {
		if !ValidAppName(n) { // database names fit this pattern too
			return MetricPlan{}, ErrBadName
		}
		if i > 0 {
			re += "|"
		}
		re += n
	}
	sel2 := fmt.Sprintf(`{job="cadvisor",name=~"%s"}`, re)
	step := Step(rng)
	rate := step
	if rate < minRateWindow {
		rate = minRateWindow
	}
	w := fmt.Sprintf("%ds", int(rate/time.Second))
	mk := func(name, unit string, agg Agg, expr, limit string) MetricSpec {
		return MetricSpec{Name: name, Unit: unit, Agg: agg, LimitExpr: limit,
			Query: obs.MetricQuery{Expr: expr, Start: rng.Start, End: rng.End, Step: step}}
	}
	plan := MetricPlan{Start: rng.Start, End: rng.End, Step: step, Names: sel.Names, Windows: sel.Windows}
	plan.Specs = []MetricSpec{
		mk("cpu", "cores", AggSum,
			fmt.Sprintf(`sum by (name) (rate(container_cpu_usage_seconds_total%s[%s]))`, sel2, w),
			fmt.Sprintf(`max by (name) (container_spec_cpu_quota%s / container_spec_cpu_period%s > 0)`, sel2, sel2)),
		mk("memory", "bytes", AggSum,
			fmt.Sprintf(`sum by (name) (container_memory_working_set_bytes%s)`, sel2),
			fmt.Sprintf(`max by (name) (container_spec_memory_limit_bytes%s > 0)`, sel2)),
		mk("net_in", "bytes_per_second", AggSum,
			fmt.Sprintf(`sum by (name) (rate(container_network_receive_bytes_total%s[%s]))`, sel2, w), ""),
		mk("net_out", "bytes_per_second", AggSum,
			fmt.Sprintf(`sum by (name) (rate(container_network_transmit_bytes_total%s[%s]))`, sel2, w), ""),
	}
	return plan, nil
}

// CombineSeries re-checks every sample of the answer and combines the rest: a
// series whose `name` label is not one of the windows' containers is dropped,
// and so is any sample outside that container's window (a reused name, or a
// Prometheus that answers more than it was asked). Then the samples of one
// timestamp are summed or maxed. NaN and infinite samples are gaps. The result
// is in time order.
func CombineSeries(series []obs.MetricSeries, windows []obs.Window, agg Agg) []obs.MetricPoint {
	by := map[int64]float64{}
	has := map[int64]bool{}
	for _, s := range series {
		name := s.Labels["name"]
		for _, p := range s.Points {
			if math.IsNaN(p.V) || math.IsInf(p.V, 0) {
				continue
			}
			if _, ok := Match(windows, name, p.T); !ok {
				continue
			}
			k := p.T.UnixNano()
			switch {
			case !has[k]:
				by[k], has[k] = p.V, true
			case agg == AggMax:
				by[k] = math.Max(by[k], p.V)
			default:
				by[k] += p.V
			}
		}
	}
	out := make([]obs.MetricPoint, 0, len(by))
	for k, v := range by {
		out = append(out, obs.MetricPoint{T: time.Unix(0, k).UTC(), V: v})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].T.Before(out[j].T) })
	return out
}

// ToGrid places points on the plan's grid (start, start+step, ...). A slot with
// no sample is nil, so a gap stays a gap and is never drawn as zero. A sample is
// placed in the slot nearest to it.
func ToGrid(points []obs.MetricPoint, start, end time.Time, step time.Duration) []*float64 {
	if step <= 0 {
		return nil
	}
	n := int(end.Sub(start)/step) + 1
	if n < 1 {
		return nil
	}
	grid := make([]*float64, n)
	for _, p := range points {
		i := int((p.T.Sub(start) + step/2) / step)
		if p.T.Before(start.Add(-step/2)) || i < 0 || i >= n {
			continue
		}
		v := p.V
		grid[i] = &v
	}
	return grid
}
