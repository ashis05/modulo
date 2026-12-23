// Package configplan turns a validated version 2 modulo.yml and what the project
// has now into an ordered change list.
//
// Build is pure: no clock, no database, no randomness. The same spec and the
// same state give the same items and the same hash, whatever order the state
// rows were read in. LoadState is the only part that touches the database, and
// it uses the caller's queries, so the caller's transaction (and its project
// lock) covers it.
//
// Plans hold names and numbers only: never an environment value, a secret or a
// token.
package configplan

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/google/uuid"
)

// App is one app of the project on the source's repo and branch.
type App struct {
	Slug          string
	Active        bool // status is "active" (not "deleting")
	Root          string
	Port          int
	Health        string // "" when the app has a TCP check
	HealthTimeout int
	Memory        int
	CPU           int
	ReadOnly      bool
	// The release command ("" when none), its timeout in seconds and
	// the rollback command ("" when none).
	Release        string
	ReleaseTimeout int
	Rollback       string
	// Owned is true when the app belongs to this project's config source.
	Owned bool
	// Managed are the fields the file owns (apps.managed_fields).
	Managed []string
}

// Database is one database of the project.
type Database struct {
	Slug    string
	Kind    string // postgres or redis
	Version string
	Status  string
}

// Link is one database link of an app of the project.
type Link struct {
	App      string
	Database string
	Env      string
	// Owned is true when the link belongs to this project's config source.
	Owned bool
}

// Crate is one crate of the project.
type Crate struct {
	Slug   string
	Status string
	// QuotaMB is the panel's value; a file never changes it.
	QuotaMB int
}

// CrateLink is one crate link of an app of the project: which prefix it uses.
type CrateLink struct {
	App    string
	Crate  string
	Prefix string
}

// CrateTotals are the counts and budget the buckets_limits trigger checks.
type CrateTotals struct {
	Project  int // crates of this project, every status
	Platform int
	QuotaMB  int // sum of every crate's quota on the platform
	Links    int // crate links of this project
	// YmlLast24h is how many crates a modulo.yml created in this project in the
	// last 24 hours (the per-day cap).
	YmlLast24h int
}

// EnvKey is an environment variable name. App is "" for a project-level one.
type EnvKey struct {
	App string
	Key string
}

// Totals are the database counts and budgets the databases_limits trigger checks.
type Totals struct {
	Project  int // databases of this project, every status
	Platform int
	DiskMB   int
	MemoryMB int
	// YmlLast24h is how many databases a modulo.yml created in this project in
	// the last 24 hours (the per-day cap).
	YmlLast24h int
}

// State is what the planner needs about one project, one repo and one branch.
type State struct {
	// Connected is true when a config source feeds this project from this repo
	// and branch. Without it a plan holds only app_deploy items.
	Connected bool
	// FileVersion1 says the file at the repo root is version 1 (only used with a
	// nil spec: it is then not a version 2 spec).
	FileVersion1 bool

	Apps       []App    // apps of the project on the repo and branch
	TakenSlugs []string // every other app slug on the platform
	Databases  []Database
	Links      []Link
	EnvKeys    []EnvKey
	Totals     Totals

	Crates      []Crate
	CrateLinks  []CrateLink
	CrateTotals CrateTotals
}

// LoadState reads the state for one project, repo and branch with q (the
// caller's transaction). sourceID is the config source of the project, or
// uuid.Nil when the repo is not connected; it decides ownership.
func LoadState(ctx context.Context, q *db.Queries, projectID uuid.UUID, repoID int64, branch string, sourceID uuid.UUID) (State, error) {
	st := State{Connected: sourceID != uuid.Nil}
	owns := func(n uuid.NullUUID) bool { return st.Connected && n.Valid && n.UUID == sourceID }

	apps, err := q.PlanListApps(ctx, db.PlanListAppsParams{ProjectID: projectID, RepoID: repoID, Branch: branch})
	if err != nil {
		return State{}, fmt.Errorf("plan: list apps: %w", err)
	}
	for _, a := range apps {
		st.Apps = append(st.Apps, App{
			Slug: a.Slug, Active: a.Status == "active", Root: a.RootDir, Port: int(a.Port),
			Health: a.HealthPath.String, HealthTimeout: int(a.HealthTimeoutSeconds),
			Memory: int(a.MemoryMb), CPU: int(a.CpuMillis), ReadOnly: a.ReadOnlyRootfs,
			Owned: owns(a.ConfigSourceID), Managed: append([]string(nil), a.ManagedFields...),
		})
	}
	rel, err := q.PlanListAppRelease(ctx, db.PlanListAppReleaseParams{ProjectID: projectID, RepoID: repoID, Branch: branch})
	if err != nil {
		return State{}, fmt.Errorf("plan: list release settings: %w", err)
	}
	bySlug := map[string]db.PlanListAppReleaseRow{}
	for _, r := range rel {
		bySlug[r.Slug] = r
	}
	for i := range st.Apps {
		if r, ok := bySlug[st.Apps[i].Slug]; ok {
			st.Apps[i].Release = r.ReleaseCommand.String
			st.Apps[i].ReleaseTimeout = int(r.ReleaseTimeoutSeconds)
			st.Apps[i].Rollback = r.RollbackCommand.String
		}
	}
	if st.TakenSlugs, err = q.PlanListTakenSlugs(ctx, db.PlanListTakenSlugsParams{ProjectID: projectID, RepoID: repoID, Branch: branch}); err != nil {
		return State{}, fmt.Errorf("plan: list app names: %w", err)
	}
	dbs, err := q.PlanListDatabases(ctx, projectID)
	if err != nil {
		return State{}, fmt.Errorf("plan: list databases: %w", err)
	}
	for _, d := range dbs {
		st.Databases = append(st.Databases, Database{Slug: d.Slug, Kind: d.Kind, Version: d.Version, Status: d.Status})
	}
	links, err := q.PlanListLinks(ctx, projectID)
	if err != nil {
		return State{}, fmt.Errorf("plan: list links: %w", err)
	}
	for _, l := range links {
		st.Links = append(st.Links, Link{App: l.AppSlug, Database: l.DatabaseSlug, Env: l.EnvKey, Owned: owns(l.ConfigSourceID)})
	}
	envs, err := q.PlanListEnvKeys(ctx, projectID)
	if err != nil {
		return State{}, fmt.Errorf("plan: list env names: %w", err)
	}
	for _, e := range envs {
		st.EnvKeys = append(st.EnvKeys, EnvKey{App: e.AppSlug.String, Key: e.Key})
	}
	tot, err := q.PlanDatabaseTotals(ctx, projectID)
	if err != nil {
		return State{}, fmt.Errorf("plan: database totals: %w", err)
	}
	st.Totals = Totals{Project: int(tot.ProjectCount), Platform: int(tot.PlatformCount), DiskMB: int(tot.DiskMb), MemoryMB: int(tot.MemoryMb)}
	n, err := q.CountYmlDatabasesSince(ctx, db.CountYmlDatabasesSinceParams{ProjectID: projectID, Since: time.Now().Add(-24 * time.Hour)})
	if err != nil {
		return State{}, fmt.Errorf("plan: count recent databases: %w", err)
	}
	st.Totals.YmlLast24h = int(n)

	crates, err := q.PlanListBuckets(ctx, projectID)
	if err != nil {
		return State{}, fmt.Errorf("plan: list crates: %w", err)
	}
	for _, c := range crates {
		st.Crates = append(st.Crates, Crate{Slug: c.Slug, Status: c.Status, QuotaMB: int(c.QuotaMb)})
	}
	cl, err := q.PlanListBucketLinks(ctx, projectID)
	if err != nil {
		return State{}, fmt.Errorf("plan: list crate links: %w", err)
	}
	for _, l := range cl {
		st.CrateLinks = append(st.CrateLinks, CrateLink{App: l.AppSlug, Crate: l.BucketSlug, Prefix: l.EnvPrefix})
	}
	ct, err := q.PlanBucketTotals(ctx, projectID)
	if err != nil {
		return State{}, fmt.Errorf("plan: crate totals: %w", err)
	}
	st.CrateTotals = CrateTotals{Project: int(ct.ProjectCount), Platform: int(ct.PlatformCount), QuotaMB: int(ct.QuotaMb), Links: int(ct.LinkCount)}
	cn, err := q.CountYmlBucketsSince(ctx, db.CountYmlBucketsSinceParams{ProjectID: projectID, Since: time.Now().Add(-24 * time.Hour)})
	if err != nil {
		return State{}, fmt.Errorf("plan: count recent crates: %w", err)
	}
	st.CrateTotals.YmlLast24h = int(cn)
	return st, nil
}

// normalized returns a copy with every list sorted, so Build never depends on
// the order rows were read in.
func (s State) normalized() State {
	n := s
	n.Apps = append([]App(nil), s.Apps...)
	sort.Slice(n.Apps, func(i, j int) bool { return n.Apps[i].Slug < n.Apps[j].Slug })
	n.TakenSlugs = append([]string(nil), s.TakenSlugs...)
	sort.Strings(n.TakenSlugs)
	n.Databases = append([]Database(nil), s.Databases...)
	sort.Slice(n.Databases, func(i, j int) bool { return n.Databases[i].Slug < n.Databases[j].Slug })
	n.Links = append([]Link(nil), s.Links...)
	sort.Slice(n.Links, func(i, j int) bool {
		a, b := n.Links[i], n.Links[j]
		if a.App != b.App {
			return a.App < b.App
		}
		if a.Database != b.Database {
			return a.Database < b.Database
		}
		return a.Env < b.Env
	})
	n.EnvKeys = append([]EnvKey(nil), s.EnvKeys...)
	sort.Slice(n.EnvKeys, func(i, j int) bool {
		a, b := n.EnvKeys[i], n.EnvKeys[j]
		if a.App != b.App {
			return a.App < b.App
		}
		return a.Key < b.Key
	})
	n.Crates = append([]Crate(nil), s.Crates...)
	sort.Slice(n.Crates, func(i, j int) bool { return n.Crates[i].Slug < n.Crates[j].Slug })
	n.CrateLinks = append([]CrateLink(nil), s.CrateLinks...)
	sort.Slice(n.CrateLinks, func(i, j int) bool {
		a, b := n.CrateLinks[i], n.CrateLinks[j]
		if a.App != b.App {
			return a.App < b.App
		}
		if a.Crate != b.Crate {
			return a.Crate < b.Crate
		}
		return a.Prefix < b.Prefix
	})
	for i := range n.Apps {
		n.Apps[i].Managed = append([]string(nil), n.Apps[i].Managed...)
		sort.Strings(n.Apps[i].Managed)
	}
	return n
}

func joinNames(ns []string) string {
	c := append([]string(nil), ns...)
	sort.Strings(c)
	return strings.Join(c, ", ")
}
