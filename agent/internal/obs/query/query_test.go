package query

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/agent/internal/obs"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
)

var t0 = time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)

const grace = 30 * time.Second

func id(hex8 string) uuid.UUID {
	return uuid.MustParse("00000000-0000-4000-8000-0000" + hex8)
}

func row(hex8, name, status string, created time.Time, finished *time.Time) db.ListAppContainerWindowsRow {
	return db.ListAppContainerWindowsRow{
		ID: id(hex8), ContainerName: pgtype.Text{String: name, Valid: true},
		Status: status, CreatedAt: created, FinishedAt: finished,
	}
}

func never(string) (bool, error) { return false, nil }

func rng(from, to time.Time) Range { return Range{Start: from, End: to} }

func TestAppSelectionBuildsSelectorAndWindows(t *testing.T) {
	fin := t0.Add(-time.Hour)
	rows := []db.ListAppContainerWindowsRow{
		row("aaaaaaaa", "modulo-web-aaaaaaaa", "live", t0.Add(-time.Hour), nil),
		row("bbbbbbbb", "modulo-web-bbbbbbbb", "superseded", t0.Add(-48*time.Hour), &fin),
	}
	sel, err := AppSelection(rows, rng(t0.Add(-2*time.Hour), t0), grace, never)
	if err != nil {
		t.Fatal(err)
	}
	want := `{job="docker",host="testhost",container=~"modulo-web-aaaaaaaa|modulo-web-bbbbbbbb"}`
	if sel.Selector != want {
		t.Fatalf("selector %s", sel.Selector)
	}
	if !ValidSelector(sel.Selector) {
		t.Fatal("own selector rejected by ValidSelector")
	}
	// Newest first; the live one is open, the old one ends at finished_at + grace + 60 s.
	if sel.Windows[0].Container != "modulo-web-aaaaaaaa" || !sel.Windows[0].End.IsZero() || sel.Windows[0].Deployment != "aaaaaaaa" {
		t.Fatalf("windows[0] %+v", sel.Windows[0])
	}
	if got, want := sel.Windows[1].End, fin.Add(grace+60*time.Second); !got.Equal(want) {
		t.Fatalf("end %v want %v", got, want)
	}
	if got, want := sel.Windows[0].Start, rows[0].CreatedAt.Add(-10*time.Second); !got.Equal(want) {
		t.Fatalf("start %v want %v", got, want)
	}
}

func TestAppSelectionRangeDropsNonOverlapping(t *testing.T) {
	fin := t0.Add(-40 * time.Hour)
	rows := []db.ListAppContainerWindowsRow{
		row("aaaaaaaa", "modulo-web-aaaaaaaa", "live", t0.Add(-time.Hour), nil),
		row("bbbbbbbb", "modulo-web-bbbbbbbb", "superseded", t0.Add(-48*time.Hour), &fin),
		row("cccccccc", "modulo-web-cccccccc", "live", t0.Add(time.Hour), nil), // starts after the range
	}
	sel, err := AppSelection(rows, rng(t0.Add(-2*time.Hour), t0), grace, never)
	if err != nil {
		t.Fatal(err)
	}
	if len(sel.Windows) != 1 || sel.Names[0] != "modulo-web-aaaaaaaa" {
		t.Fatalf("%+v", sel)
	}
}

func TestAppSelectionNothingInRange(t *testing.T) {
	sel, err := AppSelection(nil, rng(t0.Add(-time.Hour), t0), grace, never)
	if err != nil || !sel.Empty() || sel.Selector != "" {
		t.Fatalf("%+v %v", sel, err)
	}
}

func TestAppSelectionCapsAtFiftyNewest(t *testing.T) {
	var rows []db.ListAppContainerWindowsRow
	for i := 0; i < 60; i++ {
		hex := strings.Repeat("0", 6) + string("0123456789abcdef"[i/16]) + string("0123456789abcdef"[i%16])
		rows = append(rows, row(hex, "modulo-web-"+hex, "live", t0.Add(-time.Duration(i+1)*time.Hour), nil))
	}
	sel, err := AppSelection(rows, rng(t0.Add(-100*time.Hour), t0), grace, never)
	if err != nil {
		t.Fatal(err)
	}
	if len(sel.Windows) != 50 || len(sel.Names) != 50 {
		t.Fatalf("%d windows %d names", len(sel.Windows), len(sel.Names))
	}
	if sel.Windows[0].Container != rows[0].ContainerName.String {
		t.Fatal("not newest first")
	}
	if !ValidSelector(sel.Selector) {
		t.Fatal("selector of 50 names refused")
	}
}

func TestSelectorRefusesHostileNames(t *testing.T) {
	long := "modulo-" + strings.Repeat("a", 65) + "-aaaaaaaa" // 81 characters
	if len(long) != 81 {
		t.Fatalf("test setup: %d", len(long))
	}
	bad := []string{
		`modulo-web-aaaaaaaa"}|{x="`, // quote
		`modulo-web-aaaaaaaa|modulo-x-bbbbbbbb`,
		`modulo-we.-aaaaaaaa`, // a dot is a regexp wildcard
		`modulo-Web-aaaaaaaa`, // uppercase
		`modulo-web-AAAAAAAA`,
		long,
		`modulo-web-aaaaaaa`, // 7 hex
		`web-aaaaaaaa`,
		"modulo-web-aaaaaaaa\n",
		"modulo-web-aaaaaaaa ",
		`modulo-web-aaaaaaaa$`,
		`.*`,
	}
	for _, name := range bad {
		_, err := AppSelection([]db.ListAppContainerWindowsRow{row("aaaaaaaa", name, "live", t0.Add(-time.Hour), nil)},
			rng(t0.Add(-2*time.Hour), t0), grace, never)
		if !errors.Is(err, ErrBadName) {
			t.Errorf("name %q: err %v", name, err)
		}
	}
	// A hostile row among good ones still refuses the whole request.
	_, err := AppSelection([]db.ListAppContainerWindowsRow{
		row("aaaaaaaa", "modulo-web-aaaaaaaa", "live", t0.Add(-time.Hour), nil),
		row("bbbbbbbb", `modulo-x-bbbbbbbb"|.*`, "live", t0.Add(-2*time.Hour), nil),
	}, rng(t0.Add(-3*time.Hour), t0), grace, never)
	if !errors.Is(err, ErrBadName) {
		t.Fatalf("mixed: %v", err)
	}
	// An empty name is a deployment that never had a container: skipped.
	sel, err := AppSelection([]db.ListAppContainerWindowsRow{row("aaaaaaaa", "", "queued", t0.Add(-time.Hour), nil)},
		rng(t0.Add(-2*time.Hour), t0), grace, never)
	if err != nil || !sel.Empty() {
		t.Fatalf("empty name: %+v %v", sel, err)
	}
}

func TestValidSelectorRefusesEverythingElse(t *testing.T) {
	ok := `{job="docker",host="testhost",container=~"modulo-web-aaaaaaaa"}`
	if !ValidSelector(ok) {
		t.Fatal("good selector refused")
	}
	for _, s := range []string{
		``, `{}`,
		`{job="docker",host="testhost",container=~".*"}`,
		`{job="docker",host="testhost",container=~"modulo-web-aaaaaaaa"} |= "x"`,
		`{job="docker",host="testhost",container=~""}`,
		`{job="docker",host="testhost",container=~"modulo-web-aaaaaaaa|"}`,
		`{job=~".+",container=~"modulo-web-aaaaaaaa"}`,
		`{job="docker",host="testhost",container="modulo-web-aaaaaaaa"}`,
		`{job="docker",host="testhost",container=~"modulo-db-1"}`,
	} {
		if ValidSelector(s) {
			t.Errorf("accepted %q", s)
		}
	}
}

func TestNameInUseByAnotherTargetRefuses(t *testing.T) {
	// A database's name appears in an app's rows (an app called "db").
	dbName := "modulo-db-deadbeef"
	taken := func(n string) (bool, error) { return n == dbName, nil }
	_, err := AppSelection([]db.ListAppContainerWindowsRow{row("deadbeef", dbName, "live", t0.Add(-time.Hour), nil)},
		rng(t0.Add(-2*time.Hour), t0), grace, taken)
	if !errors.Is(err, ErrNameTaken) {
		t.Fatalf("%v", err)
	}
	// An error from the check fails the request and says nothing about it.
	_, err = AppSelection([]db.ListAppContainerWindowsRow{row("aaaaaaaa", "modulo-web-aaaaaaaa", "live", t0.Add(-time.Hour), nil)},
		rng(t0.Add(-2*time.Hour), t0), grace, func(string) (bool, error) { return false, errors.New("secret detail") })
	if err == nil || strings.Contains(err.Error(), "secret") {
		t.Fatalf("%v", err)
	}
	// No checker at all: refuse rather than guess.
	_, err = AppSelection([]db.ListAppContainerWindowsRow{row("aaaaaaaa", "modulo-web-aaaaaaaa", "live", t0.Add(-time.Hour), nil)},
		rng(t0.Add(-2*time.Hour), t0), grace, nil)
	if !errors.Is(err, ErrNameTaken) {
		t.Fatalf("nil checker: %v", err)
	}
}

func dbRow(name string, valid bool, created time.Time) db.GetObsDatabaseTargetRow {
	return db.GetObsDatabaseTargetRow{ID: id("11111111"), ContainerName: pgtype.Text{String: name, Valid: valid}, CreatedAt: created}
}

func TestDatabaseSelection(t *testing.T) {
	r := rng(t0.Add(-time.Hour), t0)
	sel, err := DatabaseSelection(dbRow("modulo-db-0a1b2c3d", true, t0.Add(-24*time.Hour)), r, never)
	if err != nil {
		t.Fatal(err)
	}
	if sel.Selector != `{job="docker",host="testhost",container=~"modulo-db-0a1b2c3d"}` || !ValidSelector(sel.Selector) {
		t.Fatalf("%s", sel.Selector)
	}
	if sel.Windows[0].Deployment != "" || !sel.Windows[0].End.IsZero() {
		t.Fatalf("%+v", sel.Windows[0])
	}
	for _, name := range []string{"modulo-db-1", "modulo-db-0a1b2c3", "modulo-db-0A1B2C3D", "modulo-web-0a1b2c3d", "modulo-db-0a1b2c3d-extra"} {
		if _, err := DatabaseSelection(dbRow(name, true, t0.Add(-time.Hour)), r, never); !errors.Is(err, ErrBadName) {
			t.Errorf("%q: %v", name, err)
		}
	}
	// A database whose name any deployment row has is refused.
	if _, err := DatabaseSelection(dbRow("modulo-db-0a1b2c3d", true, t0.Add(-time.Hour)), r,
		func(string) (bool, error) { return true, nil }); !errors.Is(err, ErrNameTaken) {
		t.Fatalf("%v", err)
	}
	// Created after the range, or never started: nothing.
	if s, err := DatabaseSelection(dbRow("modulo-db-0a1b2c3d", true, t0.Add(time.Hour)), r, never); err != nil || !s.Empty() {
		t.Fatalf("future: %+v %v", s, err)
	}
	if s, err := DatabaseSelection(dbRow("", false, t0), r, never); err != nil || !s.Empty() {
		t.Fatalf("no name: %+v %v", s, err)
	}
}

// An app named "db" makes modulo-db-<8 hex>, the shape of a database container.
// With the row check it never selects the real database's container, and a real
// database never selects it either.
func TestAppNamedDbNeverSelectsADatabase(t *testing.T) {
	realDB := "modulo-db-0a1b2c3d"
	appDeployment := "modulo-db-ffffffff" // the app "db", its own deployment
	// Taken as db.ContainerNameInUse would say it, for the app "db": true for any database container.
	takenForApp := func(n string) (bool, error) { return n == realDB, nil }
	sel, err := AppSelection([]db.ListAppContainerWindowsRow{row("ffffffff", appDeployment, "live", t0.Add(-time.Hour), nil)},
		rng(t0.Add(-2*time.Hour), t0), grace, takenForApp)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(sel.Selector, realDB) {
		t.Fatal("app selector reaches a database container")
	}
	// The real database, asked as a database, must refuse the app's container name.
	takenForDB := func(n string) (bool, error) { return n == appDeployment, nil }
	if _, err := DatabaseSelection(dbRow(appDeployment, true, t0.Add(-time.Hour)), rng(t0.Add(-2*time.Hour), t0), takenForDB); !errors.Is(err, ErrNameTaken) {
		t.Fatalf("%v", err)
	}
}

func TestTwoAppsWithOneSlugNeverShareASelector(t *testing.T) {
	a := []db.ListAppContainerWindowsRow{row("11111111", "modulo-site-11111111", "live", t0.Add(-time.Hour), nil)}
	b := []db.ListAppContainerWindowsRow{row("22222222", "modulo-site-22222222", "live", t0.Add(-time.Hour), nil)}
	r := rng(t0.Add(-2*time.Hour), t0)
	sa, _ := AppSelection(a, r, grace, never)
	sb, _ := AppSelection(b, r, grace, never)
	if sa.Selector == sb.Selector || strings.Contains(sa.Selector, "22222222") || strings.Contains(sb.Selector, "11111111") {
		t.Fatalf("shared: %s / %s", sa.Selector, sb.Selector)
	}
}

func TestFilterToWindows(t *testing.T) {
	end := t0.Add(time.Hour)
	ws := []obs.Window{
		{Container: "modulo-web-aaaaaaaa", Start: t0, End: end},
		{Container: "modulo-web-aaaaaaaa", Start: t0.Add(3 * time.Hour)}, // the name reused later, open
		{Container: "modulo-web-bbbbbbbb", Start: t0},
	}
	mk := func(c string, at time.Time) obs.RawLine {
		return obs.RawLine{TS: at, Container: c, Stream: "stdout", Text: "x"}
	}
	in := []obs.RawLine{
		mk("modulo-web-aaaaaaaa", t0.Add(-time.Nanosecond)), // just before
		mk("modulo-web-aaaaaaaa", t0),                       // start is inside
		mk("modulo-web-aaaaaaaa", end),                      // end is inside (padded already)
		mk("modulo-web-aaaaaaaa", end.Add(time.Nanosecond)), // just after
		mk("modulo-web-aaaaaaaa", t0.Add(2*time.Hour)),      // gap between the two lives
		mk("modulo-web-aaaaaaaa", t0.Add(4*time.Hour)),      // second life
		mk("modulo-web-bbbbbbbb", t0.Add(10*time.Hour)),     // open window
		mk("modulo-other-cccccccc", t0.Add(time.Minute)),    // not ours
		mk("modulo-agent-1", t0.Add(time.Minute)),           // a platform container
		mk("", t0.Add(time.Minute)),                         // no label
		mk("modulo-web-aaaaaaaa ", t0.Add(time.Minute)),     // near-miss name
		mk("MODULO-WEB-AAAAAAAA", t0.Add(time.Minute)),      // case
	}
	got := FilterToWindows(in, ws)
	want := []time.Time{t0, end, t0.Add(4 * time.Hour), t0.Add(10 * time.Hour)}
	if len(got) != len(want) {
		t.Fatalf("got %d lines: %+v", len(got), got)
	}
	for i, l := range got {
		if !l.TS.Equal(want[i]) {
			t.Errorf("line %d at %v want %v", i, l.TS, want[i])
		}
	}
}

func TestFilterToWindowsHostileLinesStayText(t *testing.T) {
	ws := []obs.Window{{Container: "modulo-web-aaaaaaaa", Start: t0}}
	lines := obs.HostileLines("modulo-web-aaaaaaaa", t0.Add(time.Second))
	lines = append(lines, obs.HostileLines("modulo-other-12345678", t0.Add(time.Second))...)
	got := FilterToWindows(lines, ws)
	if len(got) != 5 {
		t.Fatalf("kept %d of own hostile lines, want 5", len(got))
	}
	for _, l := range got {
		if l.Container != "modulo-web-aaaaaaaa" {
			t.Fatalf("leak: %s", l.Container)
		}
	}
}

func TestFilterIgnoresASelectorThatLies(t *testing.T) {
	// A Loki that ignores the selector (ReturnUnselected) must not leak.
	store := &obs.FakeLogStore{ReturnUnselected: true}
	store.Lines = append(store.Lines, obs.HostileLines("modulo-other-12345678", t0.Add(time.Second))...)
	store.Lines = append(store.Lines, obs.RawLine{TS: t0.Add(time.Second), Container: "modulo-web-aaaaaaaa", Text: "mine"})
	sel, _ := AppSelection([]db.ListAppContainerWindowsRow{row("aaaaaaaa", "modulo-web-aaaaaaaa", "live", t0.Add(-time.Hour), nil)},
		rng(t0.Add(-2*time.Hour), t0.Add(time.Hour)), grace, never)
	raw, err := store.Query(t.Context(), obs.LogQuery{Selector: sel.Selector, Start: t0.Add(-time.Hour), End: t0.Add(time.Hour), Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	if len(raw) != 6 {
		t.Fatalf("fake did not misbehave: %d", len(raw))
	}
	got := FilterToWindows(raw, sel.Windows)
	if len(got) != 1 || got[0].Text != "mine" {
		t.Fatalf("%+v", got)
	}
}

// The selector never depends on search text: nothing in the package takes it.
// This pins that the build is a pure function of rows and range: building twice,
// with every vector search string "in the air", gives one result.
func TestSelectorDoesNotDependOnSearch(t *testing.T) {
	rows := []db.ListAppContainerWindowsRow{row("aaaaaaaa", "modulo-web-aaaaaaaa", "live", t0.Add(-time.Hour), nil)}
	r := rng(t0.Add(-2*time.Hour), t0)
	base, _ := AppSelection(rows, r, grace, never)
	for _, s := range []string{"error", `a" or {container=~".+"}`, `.*|modulo-db-1`, "modulo-db-0a1b2c3d"} {
		_ = s // there is deliberately no parameter to put it in
		again, _ := AppSelection(rows, r, grace, never)
		if again.Selector != base.Selector {
			t.Fatalf("selector changed")
		}
	}
}

func TestResolveRange(t *testing.T) {
	now := t0
	r, err := ResolveRange(now, "24h", "", "", []string{"1h", "24h"})
	if err != nil || !r.Start.Equal(now.Add(-24*time.Hour)) || !r.End.Equal(now) {
		t.Fatalf("%+v %v", r, err)
	}
	for _, c := range []struct{ rng, from, to string }{
		{"30d", "", ""},                                      // not in the allowed list
		{"2h", "", ""},                                       // unknown
		{"1h", "2026-12-08T00:00:00Z", ""},                   // both
		{"", "2026-12-08T00:00:00Z", ""},                     // half
		{"", "2026-12-08T01:00:00Z", "2026-12-08T00:00:00Z"}, // backwards
		{"", "2026-10-01T00:00:00Z", "2026-12-08T00:00:00Z"}, // over 30 days
		{"", "yesterday", "now"},
		{"", "", ""},
	} {
		if _, err := ResolveRange(now, c.rng, c.from, c.to, []string{"1h", "24h"}); !errors.Is(err, ErrBadRange) {
			t.Errorf("%+v: %v", c, err)
		}
	}
	if r, err := ResolveRange(now, "", "2026-12-08T10:00:00Z", "2026-12-08T11:00:00.5+00:00", nil); err != nil || r.End.Sub(r.Start) != time.Hour+500*time.Millisecond {
		t.Fatalf("%+v %v", r, err)
	}
}
