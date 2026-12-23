package query

import (
	"math"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/agent/internal/obs"
	"github.com/ashis05/modulo/contracts"
)

func TestStepKeepsAtMost400Points(t *testing.T) {
	for _, d := range []time.Duration{time.Hour, 24 * time.Hour, 7 * 24 * time.Hour, 30 * 24 * time.Hour} {
		r := rng(t0.Add(-d), t0)
		step := Step(r)
		if step < 30*time.Second || step%(30*time.Second) != 0 {
			t.Errorf("%v: step %v", d, step)
		}
		if n := int(d/step) + 1; n > contracts.ObsMaxPointsAtMax {
			t.Errorf("%v: %d points", d, n)
		}
	}
}

func TestMetricQueries(t *testing.T) {
	rows := []db.ListAppContainerWindowsRow{
		row("aaaaaaaa", "modulo-web-aaaaaaaa", "live", t0.Add(-time.Hour), nil),
		row("bbbbbbbb", "modulo-web-bbbbbbbb", "live", t0.Add(-2*time.Hour), nil),
	}
	r := rng(t0.Add(-24*time.Hour), t0)
	sel, err := AppSelection(rows, r, grace, never)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := MetricQueries(sel, r)
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Specs) != 4 || plan.Step != 240*time.Second {
		t.Fatalf("%d specs, step %v", len(plan.Specs), plan.Step)
	}
	sane := regexp.MustCompile(`^[a-z_ ()/>0-9{}=~",\[\]|-]+$`)
	for _, s := range plan.Specs {
		for _, e := range []string{s.Query.Expr, s.LimitExpr} {
			if e == "" {
				continue
			}
			if !strings.Contains(e, `job="cadvisor",name=~"modulo-web-aaaaaaaa|modulo-web-bbbbbbbb"`) || !sane.MatchString(e) {
				t.Errorf("%s: %q", s.Name, e)
			}
		}
		if !s.Query.Start.Equal(r.Start) || !s.Query.End.Equal(r.End) || s.Query.Step != plan.Step {
			t.Errorf("%s: window %+v", s.Name, s.Query)
		}
	}
	// Rate window is max(step, 90 s): 240 s here.
	if !strings.Contains(plan.Specs[0].Query.Expr, "[240s]") {
		t.Errorf("rate window: %s", plan.Specs[0].Query.Expr)
	}
	short := rng(t0.Add(-time.Hour), t0)
	p2, _ := MetricQueries(sel, short)
	if !strings.Contains(p2.Specs[0].Query.Expr, "[90s]") {
		t.Errorf("short rate window: %s", p2.Specs[0].Query.Expr)
	}
}

func TestMetricQueriesRefuseBadInput(t *testing.T) {
	r := rng(t0.Add(-time.Hour), t0)
	if _, err := MetricQueries(Selection{}, r); err == nil {
		t.Fatal("empty selection accepted")
	}
	// A hand-built selection with an injection in a name.
	bad := Selection{Names: []string{`modulo-web-aaaaaaaa"} or vector(1) #`}, Windows: []obs.Window{{Container: "x"}}}
	if _, err := MetricQueries(bad, r); err == nil {
		t.Fatal("injection accepted")
	}
	if _, err := MetricQueries(Selection{Names: []string{"modulo-web-aaaaaaaa"}, Windows: []obs.Window{{}}}, Range{}); err == nil {
		t.Fatal("no range accepted")
	}
}

func TestMetricQueriesForDatabase(t *testing.T) {
	r := rng(t0.Add(-time.Hour), t0)
	sel, err := DatabaseSelection(dbRow("modulo-db-0a1b2c3d", true, t0.Add(-24*time.Hour)), r, never)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := MetricQueries(sel, r)
	if err != nil || !strings.Contains(plan.Specs[1].Query.Expr, `name=~"modulo-db-0a1b2c3d"`) {
		t.Fatalf("%v %+v", err, plan.Specs)
	}
}

func pt(sec int, v float64) obs.MetricPoint {
	return obs.MetricPoint{T: t0.Add(time.Duration(sec) * time.Second), V: v}
}

func TestCombineSeriesRechecksNamesAndWindows(t *testing.T) {
	ws := []obs.Window{
		{Container: "modulo-web-aaaaaaaa", Start: t0, End: t0.Add(100 * time.Second)},
		{Container: "modulo-web-bbbbbbbb", Start: t0.Add(50 * time.Second)},
	}
	series := []obs.MetricSeries{
		{Labels: map[string]string{"name": "modulo-web-aaaaaaaa"}, Points: []obs.MetricPoint{pt(-30, 9), pt(0, 1), pt(60, 2), pt(130, 9)}},
		{Labels: map[string]string{"name": "modulo-web-bbbbbbbb"}, Points: []obs.MetricPoint{pt(0, 9), pt(60, 10), pt(90, 5)}},
		{Labels: map[string]string{"name": "modulo-other-cccccccc"}, Points: []obs.MetricPoint{pt(60, 1000)}}, // not ours
		{Labels: map[string]string{}, Points: []obs.MetricPoint{pt(60, 1000)}},                                // no name
		{Labels: map[string]string{"name": "modulo-web-aaaaaaaa"}, Points: []obs.MetricPoint{pt(90, math.NaN()), pt(95, math.Inf(1))}},
	}
	got := CombineSeries(series, ws, AggSum)
	// t=0: a only (1). t=60: a 2 + b 10 = 12. t=90: b 5 (a's NaN is a gap). Others dropped.
	want := map[int]float64{0: 1, 60: 12, 90: 5}
	if len(got) != len(want) {
		t.Fatalf("%+v", got)
	}
	for _, p := range got {
		sec := int(p.T.Sub(t0) / time.Second)
		if want[sec] != p.V {
			t.Errorf("t=%d: %v want %v", sec, p.V, want[sec])
		}
	}
	mx := CombineSeries(series, ws, AggMax)
	if mx[1].V != 10 {
		t.Errorf("max: %+v", mx)
	}
}

func TestToGridKeepsGaps(t *testing.T) {
	step := 30 * time.Second
	pts := []obs.MetricPoint{pt(0, 1), pt(60, 3), pt(61, 4), pt(500, 9)}
	g := ToGrid(pts, t0, t0.Add(120*time.Second), step)
	if len(g) != 5 {
		t.Fatalf("len %d", len(g))
	}
	if g[0] == nil || *g[0] != 1 || g[1] != nil || g[3] != nil || g[4] != nil || g[2] == nil || *g[2] != 4 {
		t.Fatalf("%v", g)
	}
	if ToGrid(nil, t0, t0.Add(time.Minute), 0) != nil {
		t.Fatal("zero step")
	}
}
