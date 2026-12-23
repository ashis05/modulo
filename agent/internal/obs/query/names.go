// Package query builds every Loki selector and PromQL expression the agent
// sends, and re-checks everything that comes back. It is the isolation core of
// observability.
//
// Nothing here takes user text. Names come from database rows, are validated
// against strict patterns and a "taken by someone else" check, and are the only
// variable part of a query. The search text is not an input to any function in
// this package.
package query

import (
	"errors"
	"regexp"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/agent/internal/obs"
	"github.com/google/uuid"
)

// Errors carry no names or text: they are fixed strings.
var (
	ErrBadName   = errors.New("obs query: container name not acceptable")
	ErrNameTaken = errors.New("obs query: container name belongs to another target")
	ErrBadRange  = errors.New("obs query: bad time range")
)

const (
	// MaxAppWindows is how many container windows one app query may select (newest first).
	MaxAppWindows = 50
	maxNameLen    = 80

	// A window starts this long before the deployment started, and (for a
	// finished deployment) ends this long after finished_at + the deploy grace.
	startPad = 10 * time.Second
	endPad   = 60 * time.Second

	selectorJob = "docker"
)

// hostLabel is the value of the host="" label the log shipper puts on every
// line. It comes from OBS_HOST_LABEL; SetHostLabel runs once at startup, before
// any query is built.
var hostLabel atomic.Value // string

// SetHostLabel sets the host label every selector carries. It reports false
// (and changes nothing) for a value that could break out of a quoted label.
func SetHostLabel(v string) bool {
	if !hostLabelRe.MatchString(v) {
		return false
	}
	hostLabel.Store(v)
	return true
}

var hostLabelRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,62}$`)

func selectorHost() string {
	v, _ := hostLabel.Load().(string)
	return v
}

var (
	appNameRe = regexp.MustCompile(`^modulo-[a-z0-9-]+-[0-9a-f]{8}$`)
	dbNameRe  = regexp.MustCompile(`^modulo-db-[0-9a-f]{8}$`)
)

// ValidAppName reports whether s may be an app deployment's container name.
func ValidAppName(s string) bool {
	return len(s) <= maxNameLen && appNameRe.MatchString(s)
}

// ValidDatabaseName reports whether s may be a managed database's container name
// (never Modulo's own Postgres, modulo-db-1).
func ValidDatabaseName(s string) bool {
	return len(s) <= maxNameLen && dbNameRe.MatchString(s)
}

// Taken reports whether a container name belongs to anything other than the
// target being queried. For an app: a managed database, or a deployment of any
// other app (db.ContainerNameInUse with except_app_id = the app). For a
// database: any deployment, or another database. The handler builds it from the
// queries; an error from it fails the request.
type Taken func(name string) (bool, error)

// Range is a time range: Start inclusive, End exclusive (as Loki).
type Range struct{ Start, End time.Time }

func (r Range) valid() bool { return !r.Start.IsZero() && r.End.After(r.Start) }

// Selection is what a query may touch: the selector (no user text), the
// windows every returned entry is re-checked against, and the names in it.
type Selection struct {
	Selector string
	Windows  []obs.Window
	Names    []string // sorted, unique
}

// Empty reports whether nothing ever ran in the range (the "no_container" case).
// An empty selection has no selector: never send one.
func (s Selection) Empty() bool { return len(s.Windows) == 0 }

// AppSelection builds the selection for an app from ListAppContainerWindows
// rows of ONE app id. grace is DEPLOY_GRACE. Every name in the rows must match
// the pattern, and every selected name must not be taken; a failure is an
// error (a bug or a corrupt row), never a silently shorter selector.
func AppSelection(rows []db.ListAppContainerWindowsRow, rng Range, grace time.Duration, taken Taken) (Selection, error) {
	if !rng.valid() {
		return Selection{}, ErrBadRange
	}
	var ws []obs.Window
	for _, r := range rows {
		if !r.ContainerName.Valid || r.ContainerName.String == "" {
			continue
		}
		name := r.ContainerName.String
		if !ValidAppName(name) {
			return Selection{}, ErrBadName
		}
		w := obs.Window{Container: name, Deployment: shortID(r.ID), Start: appStart(r), End: appEnd(r, grace)}
		if overlaps(w, rng) {
			ws = append(ws, w)
		}
	}
	// Newest first, at most 50.
	sort.SliceStable(ws, func(i, j int) bool { return ws[i].Start.After(ws[j].Start) })
	if len(ws) > MaxAppWindows {
		ws = ws[:MaxAppWindows]
	}
	return finish(ws, taken)
}

// DatabaseSelection builds the selection for a managed database from its row.
// The name must be modulo-db-<8 hex> and must not be any deployment's.
func DatabaseSelection(row db.GetObsDatabaseTargetRow, rng Range, taken Taken) (Selection, error) {
	if !rng.valid() {
		return Selection{}, ErrBadRange
	}
	if !row.ContainerName.Valid || row.ContainerName.String == "" {
		return Selection{}, nil // never started: nothing to read
	}
	name := row.ContainerName.String
	if !ValidDatabaseName(name) {
		return Selection{}, ErrBadName
	}
	w := obs.Window{Container: name, Start: row.CreatedAt}
	if !overlaps(w, rng) {
		return Selection{}, nil
	}
	return finish([]obs.Window{w}, taken)
}

func finish(ws []obs.Window, taken Taken) (Selection, error) {
	if len(ws) == 0 {
		return Selection{}, nil
	}
	seen := map[string]bool{}
	var names []string
	for _, w := range ws {
		if seen[w.Container] {
			continue
		}
		seen[w.Container] = true
		if taken == nil {
			return Selection{}, ErrNameTaken // no way to check: refuse
		}
		t, err := taken(w.Container)
		if err != nil {
			return Selection{}, errors.New("obs query: name check failed")
		}
		if t {
			return Selection{}, ErrNameTaken
		}
		names = append(names, w.Container)
	}
	sort.Strings(names)
	return Selection{Selector: buildSelector(names), Windows: ws, Names: names}, nil
}

func buildSelector(names []string) string {
	return `{job="` + selectorJob + `",host="` + selectorHost() + `",container=~"` + strings.Join(names, "|") + `"}`
}

// ValidSelector reports whether s is exactly a selector this package builds:
// the constants and one to 50 acceptable names. The Loki client refuses anything
// else, so a bug elsewhere cannot send an arbitrary query.
func ValidSelector(s string) bool {
	h := selectorHost()
	if h == "" {
		return false // no host label configured: build nothing, accept nothing
	}
	pre := `{job="` + selectorJob + `",host="` + h + `",container=~"`
	const post = `"}`
	if len(s) < len(pre)+len(post) || !strings.HasPrefix(s, pre) || !strings.HasSuffix(s, post) {
		return false
	}
	parts := strings.Split(s[len(pre):len(s)-len(post)], "|")
	if len(parts) > MaxAppWindows {
		return false
	}
	for _, p := range parts {
		if !ValidAppName(p) { // database names fit the app pattern too
			return false
		}
	}
	return true
}

func shortID(id uuid.UUID) string {
	s := id.String()
	return s[len(s)-8:]
}

func appStart(r db.ListAppContainerWindowsRow) time.Time {
	t := r.CreatedAt
	if r.StartedAt != nil {
		t = *r.StartedAt
	}
	return t.Add(-startPad)
}

// appEnd is open (zero) while the deployment may still run, and otherwise
// finished_at + grace + a stop budget: finished_at is the cutover, not the stop.
func appEnd(r db.ListAppContainerWindowsRow, grace time.Duration) time.Time {
	switch r.Status {
	case "queued", "deploying", "live":
		return time.Time{}
	}
	if r.FinishedAt == nil {
		return time.Time{} // stop unknown: stays open; the name is still this deployment's own
	}
	return r.FinishedAt.Add(grace + endPad)
}

func overlaps(w obs.Window, r Range) bool {
	return w.Start.Before(r.End) && (w.End.IsZero() || w.End.After(r.Start))
}

// Match returns the window that admits an entry of container at t, if any.
// With a reused name there can be several windows for one container; the first
// that contains t wins.
func Match(windows []obs.Window, container string, t time.Time) (obs.Window, bool) {
	for _, w := range windows {
		if w.Container == container && w.Contains(t) {
			return w, true
		}
	}
	return obs.Window{}, false
}

// FilterToWindows drops every entry whose container is not one of the windows'
// or whose time is outside that container's window. It deliberately returns no
// count of what it dropped: a count would depend on raw lines.
func FilterToWindows(lines []obs.RawLine, windows []obs.Window) []obs.RawLine {
	out := make([]obs.RawLine, 0, len(lines))
	for _, l := range lines {
		if _, ok := Match(windows, l.Container, l.TS); ok {
			out = append(out, l)
		}
	}
	return out
}

var rangeDurations = map[string]time.Duration{
	"15m": 15 * time.Minute, "1h": time.Hour, "6h": 6 * time.Hour,
	"24h": 24 * time.Hour, "7d": 7 * 24 * time.Hour, "30d": 30 * 24 * time.Hour,
}

// ResolveRange turns a request's range (or from and to) into a Range. allowed is
// contracts.ObsLogRanges or ObsMetricRanges. Exactly one of rng and from+to.
func ResolveRange(now time.Time, rng, from, to string, allowed []string) (Range, error) {
	if rng != "" {
		if from != "" || to != "" {
			return Range{}, ErrBadRange
		}
		d, known := rangeDurations[rng]
		ok := false
		for _, a := range allowed {
			ok = ok || a == rng
		}
		if !ok || !known {
			return Range{}, ErrBadRange
		}
		return Range{Start: now.Add(-d), End: now}, nil
	}
	if from == "" || to == "" {
		return Range{}, ErrBadRange
	}
	f, err1 := time.Parse(time.RFC3339Nano, from)
	t, err2 := time.Parse(time.RFC3339Nano, to)
	if err1 != nil || err2 != nil || !t.After(f) || t.Sub(f) > rangeDurations["30d"] {
		return Range{}, ErrBadRange
	}
	return Range{Start: f.UTC(), End: t.UTC()}, nil
}
