package configplan

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/ashis05/modulo/agent/internal/moduloyml"
	"github.com/ashis05/modulo/contracts"
)

// Plan is the ordered change list for one push.
//
// Order: problems, then notes (so a reader sees what blocks first), then the
// changes in the order they can be applied: database_create, crate_create, the
// app items (app_create, app_adopt, app_update, field_release; apps by name),
// then database_link and link_release, then crate_link and crate_link_release,
// then app_remove, then app_deploy. Inside each group items are sorted by name.
type Plan struct {
	Items []contracts.PlanItem
}

// HasProblem reports whether any item is a problem. Nothing is applied while one exists.
func (p Plan) HasProblem() bool {
	for _, it := range p.Items {
		if it.Type == contracts.PlanProblem {
			return true
		}
	}
	return false
}

// Problems returns the messages of the problem items.
func (p Plan) Problems() []string {
	var out []string
	for _, it := range p.Items {
		if it.Type == contracts.PlanProblem {
			out = append(out, it.Message)
		}
	}
	return out
}

// JSON is the plan as stored in change_requests.plan (always an array).
func (p Plan) JSON() []byte {
	items := p.Items
	if items == nil {
		items = []contracts.PlanItem{}
	}
	b, _ := json.Marshal(items)
	return b
}

// Hash is the plan hash of a push request: lowercase hex SHA-256 over
//
//	"push" "\n" commitSHA "\n" JSON(items)
//
// where JSON is the compact encoding of the ordered []contracts.PlanItem (an
// empty plan is "[]"). Build is deterministic, so the same commit and state
// give the same hash.
func (p Plan) Hash(commitSHA string) string {
	sum := sha256.Sum256([]byte("push\n" + commitSHA + "\n" + string(p.JSON())))
	return hex.EncodeToString(sum[:])
}

// AppRequestHash is the plan hash of a build, redeploy or rollback request:
// lowercase hex SHA-256 of kind, projectID, appID, commitSHA (or "") and
// sourceDeploymentID (or ""), joined by "\n", no trailing newline. The panel
// computes the same value; contracts/testdata/change_request_hash.json is the
// shared test vector.
func AppRequestHash(kind, projectID, appID, commitSHA, sourceDeploymentID string) string {
	sum := sha256.Sum256([]byte(strings.Join([]string{kind, projectID, appID, commitSHA, sourceDeploymentID}, "\n")))
	return hex.EncodeToString(sum[:])
}

var (
	reservedApps  = map[string]bool{"modulo": true, "edge": true, "www": true, "api": true, "s3": true}
	reservedEnvOK = func(k string) bool {
		return !strings.HasPrefix(k, "MODULO_") && k != "PORT" && k != "HOSTNAME"
	}
)

func appReserved(slug string) bool { return reservedApps[slug] || strings.HasPrefix(slug, "dbg-") }

func dbNameReserved(name string) bool {
	return strings.HasPrefix(name, "modulo-") || strings.Contains(name, "--")
}

// Build computes the plan. spec is nil when there is no version 2 file (not
// connected, missing, or a version 1 file): the plan then holds only app_deploy
// items, plus a note when state says the repo is connected.
func Build(spec *moduloyml.SpecV2, state State) Plan {
	st := state.normalized()
	b := &builder{st: st, appBy: map[string]App{}, taken: map[string]bool{}, dbBy: map[string]Database{}, crateBy: map[string]Crate{}}
	for _, a := range st.Apps {
		b.appBy[a.Slug] = a
	}
	for _, s := range st.TakenSlugs {
		b.taken[s] = true
	}
	for _, d := range st.Databases {
		b.dbBy[d.Slug] = d
	}
	for _, c := range st.Crates {
		b.crateBy[c.Slug] = c
	}

	if spec == nil {
		if st.Connected {
			if st.FileVersion1 {
				b.notes = append(b.notes, item(contracts.PlanNote, "", "",
					"modulo.yml is version 1. Apps are not managed from it; the databases it declares are read during each build."))
			} else {
				b.notes = append(b.notes, item(contracts.PlanNote, "", "",
					"modulo.yml was not found at the repository root. Nothing is changed and nothing is removed."))
			}
		}
		for _, a := range st.Apps {
			if a.Active {
				b.deploys = append(b.deploys, contracts.PlanItem{Type: contracts.PlanAppDeploy, App: a.Slug})
			}
		}
		return b.finish()
	}

	b.databases(spec)
	b.crates(spec)
	b.apps(spec)
	b.removals(spec)
	b.limits()
	b.crateLimits()
	return b.finish()
}

type builder struct {
	st    State
	appBy map[string]App
	taken map[string]bool
	dbBy  map[string]Database
	// crateBy are the project's crates; crateOK are the names a link may point at.
	crateBy map[string]Crate
	crateOK map[string]bool

	problems, notes []contracts.PlanItem
	dbCreates       []contracts.PlanItem
	crateCreates    []contracts.PlanItem
	crateLinkItems  []contracts.PlanItem
	appItems        []contracts.PlanItem
	linkItems       []contracts.PlanItem
	removes         []contracts.PlanItem
	deploys         []contracts.PlanItem

	newDBs      []moduloyml.DB
	newCrates   []moduloyml.Crate
	newCrateLnk int
	newApps     map[string]bool
	linkedNew   map[string]map[string]string // app -> env -> database, links this plan adds
}

func item(t contracts.PlanItemType, app, database, msg string) contracts.PlanItem {
	return contracts.PlanItem{Type: t, App: app, Database: database, Message: msg}
}

func (b *builder) problem(format string, args ...any) {
	b.problems = append(b.problems, item(contracts.PlanProblem, "", "", fmt.Sprintf(format, args...)))
}

func (b *builder) note(format string, args ...any) {
	b.notes = append(b.notes, item(contracts.PlanNote, "", "", fmt.Sprintf(format, args...)))
}

func kindName(k string) string {
	if k == string(contracts.DatabaseRedis) {
		return "Redis"
	}
	return "Postgres"
}

func (b *builder) databases(spec *moduloyml.SpecV2) {
	dbs := append([]moduloyml.DB(nil), spec.Databases...)
	sort.Slice(dbs, func(i, j int) bool { return dbs[i].Name < dbs[j].Name })
	for _, d := range dbs {
		if dbNameReserved(d.Name) {
			b.problem("database name `%s` is reserved", d.Name)
			continue
		}
		if !reservedEnvOK(d.Env) {
			b.problem("database `%s`: variable %s is reserved", d.Name, d.Env)
			continue
		}
		ex, found := b.dbBy[d.Name]
		if !found {
			b.newDBs = append(b.newDBs, d)
			b.dbCreates = append(b.dbCreates, contracts.PlanItem{
				Type: contracts.PlanDatabaseCreate, Database: d.Name,
				Fields: []contracts.PlanFieldChange{
					{Field: "kind", To: d.Kind},
					{Field: "version", To: strconv.Itoa(d.Version)},
					{Field: "env", To: d.Env},
				},
			})
			continue
		}
		switch {
		case ex.Kind != d.Kind:
			b.problem("database `%s` is declared as %s but already exists as %s. Rename it in modulo.yml, or delete the old database in the panel.",
				d.Name, kindName(d.Kind), kindName(ex.Kind))
		case ex.Status == string(contracts.DatabaseDeleting):
			b.problem("database `%s` is being deleted. Wait until it is gone, then push again.", d.Name)
		case ex.Status == string(contracts.DatabaseError):
			b.problem("database `%s` is in an error state. Retry or delete it in the panel, then push again.", d.Name)
		case ex.Status == string(contracts.DatabaseRenaming):
			b.problem("database `%s` is being renamed. Wait until it is done, then push again.", d.Name)
		case ex.Version != strconv.Itoa(d.Version):
			b.note("modulo.yml asks for %s %d but `%s` is %s %s. Modulo does not upgrade databases yet; it is linked as it is.",
				kindName(d.Kind), d.Version, d.Name, kindName(ex.Kind), ex.Version)
		}
	}
}

// crateNameReserved mirrors the buckets.slug CHECK beyond the parser's pattern.
func crateNameReserved(name string) bool {
	return strings.HasPrefix(name, "modulo-") || strings.Contains(name, "--")
}

// crates plans crate_create for declared crates the project does not have, and
// notes for a size that differs. An existing crate is never changed by a file.
func (b *builder) crates(spec *moduloyml.SpecV2) {
	b.crateOK = map[string]bool{}
	cs := append([]moduloyml.Crate(nil), spec.Crates...)
	sort.Slice(cs, func(i, j int) bool { return cs[i].Name < cs[j].Name })
	for _, c := range cs {
		if crateNameReserved(c.Name) {
			b.problem("crate name `%s` is reserved", c.Name)
			continue
		}
		ex, found := b.crateBy[c.Name]
		if !found {
			b.crateOK[c.Name] = true
			b.newCrates = append(b.newCrates, c)
			b.crateCreates = append(b.crateCreates, contracts.PlanItem{
				Type: contracts.PlanCrateCreate, Crate: c.Name, QuotaMB: c.QuotaMB,
			})
			continue
		}
		switch ex.Status {
		case string(contracts.CrateDeleting):
			b.problem("crate `%s` is being deleted. Wait until it is gone, then push again.", c.Name)
			continue
		case string(contracts.CrateError):
			b.problem("crate `%s` is in an error state. Retry or delete it in the panel, then push again.", c.Name)
			continue
		}
		b.crateOK[c.Name] = true
		if c.WroteQuota && c.QuotaMB != ex.QuotaMB {
			b.note("modulo.yml asks for %d MB for crate `%s` but it is %d MB. A file never changes the size of an existing crate; the panel's value stays.",
				c.QuotaMB, c.Name, ex.QuotaMB)
		}
	}
}

func (b *builder) apps(spec *moduloyml.SpecV2) {
	b.newApps = map[string]bool{}
	b.linkedNew = map[string]map[string]string{}
	declaredDB := map[string]moduloyml.DB{}
	for _, d := range spec.Databases {
		declaredDB[d.Name] = d
	}
	specCrates := map[string]moduloyml.Crate{}
	for _, c := range spec.Crates {
		specCrates[c.Name] = c
	}
	apps := append([]moduloyml.App(nil), spec.Apps...)
	sort.Slice(apps, func(i, j int) bool { return apps[i].Name < apps[j].Name })

	inFile := map[string]bool{}
	for _, fa := range apps {
		inFile[fa.Name] = true
		if appReserved(fa.Name) {
			b.problem("app name `%s` is reserved", fa.Name)
			continue
		}
		cur, exists := b.appBy[fa.Name]
		switch {
		case !exists && b.taken[fa.Name]:
			b.problem("app name `%s` is already taken. Choose another name.", fa.Name)
			continue
		case exists && !cur.Active:
			b.problem("app name `%s` is already taken. Choose another name.", fa.Name)
			continue
		case !exists:
			b.newApps[fa.Name] = true
			b.appItems = append(b.appItems, contracts.PlanItem{Type: contracts.PlanAppCreate, App: fa.Name, Fields: writtenFields(fa, nil)})
		case !cur.Owned:
			b.appItems = append(b.appItems, contracts.PlanItem{Type: contracts.PlanAppAdopt, App: fa.Name, Fields: writtenFields(fa, &cur)})
		default:
			if f := changedFields(fa, cur); len(f) > 0 {
				b.appItems = append(b.appItems, contracts.PlanItem{Type: contracts.PlanAppUpdate, App: fa.Name, Fields: f})
			}
		}
		if exists && cur.Owned {
			if f := releasedFields(fa, cur, b.ownedLinks(fa.Name), b.crateNames(fa.Name)); len(f) > 0 {
				b.appItems = append(b.appItems, contracts.PlanItem{Type: contracts.PlanFieldRelease, App: fa.Name, Fields: f})
			}
		}
		b.links(fa, exists, declaredDB)
		b.crateLinks(fa, cur, exists, specCrates)
	}
	// Apps the file no longer lists keep their rows until removals(); their links
	// go with them, so nothing is planned for them here.

	// Deploys: every active app that will exist on this repo and branch.
	var names []string
	for _, a := range b.st.Apps {
		if !a.Active {
			continue
		}
		if a.Owned && !inFile[a.Slug] {
			continue // being removed
		}
		names = append(names, a.Slug)
	}
	for n := range b.newApps {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		b.deploys = append(b.deploys, contracts.PlanItem{Type: contracts.PlanAppDeploy, App: n})
	}
}

func (b *builder) ownedLinks(app string) []string {
	var out []string
	for _, l := range b.st.Links {
		if l.App == app && l.Owned {
			out = append(out, l.Database)
		}
	}
	return out
}

// crateNames lists the crates an app is linked to now.
func (b *builder) crateNames(app string) []string {
	var out []string
	for _, l := range b.st.CrateLinks {
		if l.App == app {
			out = append(out, l.Crate)
		}
	}
	return out
}

// crateLinks plans crate_link and crate_link_release for one app of the file. A link
// that exists is never changed (a different prefix is a note); a crate the app no
// longer lists keeps its link.
func (b *builder) crateLinks(fa moduloyml.App, cur App, exists bool, declared map[string]moduloyml.Crate) {
	if !fa.Wrote(moduloyml.KeyCrates) {
		return
	}
	var mine []CrateLink
	if exists {
		for _, l := range b.st.CrateLinks {
			if l.App == fa.Name {
				mine = append(mine, l)
			}
		}
	}
	wants := append([]string(nil), fa.Crates...)
	sort.Strings(wants)
	want := map[string]bool{}
	newPrefix := map[string]string{} // prefix -> crate, links this plan adds to the app
	for _, w := range wants {
		want[w] = true
		d, ok := declared[w]
		if !ok {
			b.problem("app `%s`: crate `%s` is not declared under `crates`", fa.Name, w)
			continue
		}
		if !b.crateOK[w] {
			continue // already a problem (or reserved)
		}
		var linked *CrateLink
		for i := range mine {
			if mine[i].Crate == w {
				linked = &mine[i]
				break
			}
		}
		if linked != nil {
			if d.WrotePrefix && linked.Prefix != d.EnvPrefix {
				b.note("crate `%s` is already linked to app `%s` with the prefix %s; modulo.yml asks for %s. Modulo does not change an existing link.",
					w, fa.Name, linked.Prefix, d.EnvPrefix)
			}
			continue
		}
		if clash := b.prefixClash(fa.Name, exists, mine, newPrefix, d.EnvPrefix, w); clash != "" {
			b.problem("%s", clash)
			continue
		}
		newPrefix[d.EnvPrefix] = w
		b.newCrateLnk++
		b.crateLinkItems = append(b.crateLinkItems, contracts.PlanItem{
			Type: contracts.PlanCrateLink, App: fa.Name, Crate: w,
			Message: "variables start with " + d.EnvPrefix,
		})
	}
	// Only an app whose file already owned `crates` can have dropped a name from it.
	if exists && cur.Owned && contains(cur.Managed, moduloyml.KeyCrates) {
		for _, l := range mine {
			if !want[l.Crate] {
				// A note, not a change: nothing clears this condition, so a plan item
				// would ask for approval on every push.
				b.note("modulo.yml no longer lists crate `%s` for app `%s`. The link stays; remove the app's `crates` line to manage links in the panel again.", l.Crate, fa.Name)
			}
		}
	}
}

func contains(xs []string, s string) bool {
	for _, x := range xs {
		if x == s {
			return true
		}
	}
	return false
}

// prefixClash says why prefix cannot be a new crate link's variable prefix for the
// app, or "": another link uses it, or one of its six variables already exists.
func (b *builder) prefixClash(app string, exists bool, mine []CrateLink, added map[string]string, prefix, crate string) string {
	for _, l := range mine {
		if l.Prefix == prefix && l.Crate != crate {
			return fmt.Sprintf("app `%s`: the prefix %s is already used by the link to crate `%s`. Choose another with `env_prefix:` under the crate in modulo.yml.", app, prefix, l.Crate)
		}
	}
	if other, ok := added[prefix]; ok && other != crate {
		return fmt.Sprintf("app `%s`: crates `%s` and `%s` both use the variable prefix %s", app, other, crate, prefix)
	}
	for _, name := range contracts.CrateEnvNames(prefix) {
		for _, e := range b.st.EnvKeys {
			if e.Key == name && (e.App == "" || (exists && e.App == app)) {
				return fmt.Sprintf("app `%s`: an environment variable named %s already exists. Choose another prefix with `env_prefix:` under the crate in modulo.yml, or delete the variable.", app, name)
			}
		}
		if exists {
			for _, l := range b.st.Links {
				if l.App == app && l.Env == name {
					return fmt.Sprintf("app `%s`: the database link already sets %s. Choose another prefix with `env_prefix:` under the crate in modulo.yml.", app, name)
				}
			}
		}
	}
	return ""
}

// links plans database_link and link_release for one app of the file.
func (b *builder) links(fa moduloyml.App, exists bool, declared map[string]moduloyml.DB) {
	wants := append([]string(nil), fa.Databases...)
	sort.Strings(wants)
	want := map[string]bool{}
	for _, w := range wants {
		want[w] = true
	}

	var mine []Link
	for _, l := range b.st.Links {
		if exists && l.App == fa.Name {
			mine = append(mine, l)
		}
	}
	for _, w := range wants {
		d, ok := declared[w]
		if !ok {
			b.problem("app `%s`: database `%s` is not declared under `databases`", fa.Name, w)
			continue
		}
		if dbNameReserved(d.Name) || !reservedEnvOK(d.Env) {
			continue // already a problem from databases()
		}
		if ex, found := b.dbBy[w]; found && ex.Kind != d.Kind {
			continue // already a problem
		}
		var linked *Link
		for i := range mine {
			if mine[i].Database == w {
				linked = &mine[i]
				break
			}
		}
		if linked != nil {
			if linked.Env != d.Env {
				b.note("`%s` is already linked to app `%s` as %s; modulo.yml asks for %s. Modulo does not change an existing link.",
					w, fa.Name, linked.Env, d.Env)
			}
			continue
		}
		if clash := b.envClash(fa.Name, exists, mine, d.Env, w); clash != "" {
			b.problem("%s", clash)
			continue
		}
		if b.linkedNew[fa.Name] == nil {
			b.linkedNew[fa.Name] = map[string]string{}
		}
		b.linkedNew[fa.Name][d.Env] = w
		b.linkItems = append(b.linkItems, contracts.PlanItem{
			Type: contracts.PlanDatabaseLink, App: fa.Name, Database: w,
			Fields: []contracts.PlanFieldChange{{Field: "env", To: d.Env}},
		})
	}
	// Links this file owns and no longer declares are released (kept, editable again).
	for _, l := range mine {
		if l.Owned && !want[l.Database] {
			b.linkItems = append(b.linkItems, contracts.PlanItem{Type: contracts.PlanLinkRelease, App: fa.Name, Database: l.Database})
		}
	}
}

// envClash says why env cannot be a new link variable for the app, or "".
func (b *builder) envClash(app string, exists bool, mine []Link, env, db string) string {
	for _, l := range mine {
		if l.Env == env && l.Database != db {
			return fmt.Sprintf("app `%s`: variable %s is already set by the link to database `%s`. Choose another name with `env:` in modulo.yml.", app, env, l.Database)
		}
	}
	if other, ok := b.linkedNew[app][env]; ok && other != db {
		return fmt.Sprintf("app `%s`: databases `%s` and `%s` both use variable %s", app, other, db, env)
	}
	for _, e := range b.st.EnvKeys {
		if e.Key == env && (e.App == "" || (exists && e.App == app)) {
			return fmt.Sprintf("app `%s`: an environment variable named %s already exists. Choose another name with `env:` in modulo.yml, or delete the variable.", app, env)
		}
	}
	return ""
}

func (b *builder) removals(spec *moduloyml.SpecV2) {
	inFile := map[string]bool{}
	for _, a := range spec.Apps {
		inFile[a.Name] = true
	}
	for _, a := range b.st.Apps {
		if a.Owned && a.Active && !inFile[a.Slug] {
			b.removes = append(b.removes, contracts.PlanItem{Type: contracts.PlanAppRemove, App: a.Slug})
		}
	}
}

// limits checks what applying would refuse: the same caps as the databases_limits
// trigger and the per-build and per-day caps for databases made by the file.
func (b *builder) limits() {
	n := len(b.newDBs)
	if n == 0 {
		return
	}
	t := b.st.Totals
	if t.Project+n > contracts.MaxDatabasesPerProject {
		b.problem("this would make %d databases in the project; the limit is %d", t.Project+n, contracts.MaxDatabasesPerProject)
	}
	if t.Platform+n > contracts.MaxDatabasesPlatform {
		b.problem("the platform database limit (%d) would be reached", contracts.MaxDatabasesPlatform)
	}
	disk, mem := 0, 0
	for _, d := range b.newDBs {
		def := contracts.DatabaseDefaultsFor(contracts.DatabaseKind(d.Kind))
		disk += def.DiskQuotaMB
		mem += def.MemoryMB
	}
	if t.DiskMB+disk > contracts.DatabaseDiskBudgetMB {
		b.problem("the database disk budget (%d MB) would be exceeded", contracts.DatabaseDiskBudgetMB)
	}
	if t.MemoryMB+mem > contracts.DatabaseMemoryBudgetMB {
		b.problem("the database memory budget (%d MB) would be exceeded", contracts.DatabaseMemoryBudgetMB)
	}
	if n > contracts.MaxYmlDatabasesPerBuild {
		b.problem("modulo.yml would create %d new databases at once; the limit is %d. Declare fewer now and add the rest in a later push.", n, contracts.MaxYmlDatabasesPerBuild)
	}
	if t.YmlLast24h+n > contracts.MaxYmlDatabasesPerDay {
		b.problem("modulo.yml has already created %d databases in this project in the last 24 hours; the limit is %d. Try again later.", t.YmlLast24h, contracts.MaxYmlDatabasesPerDay)
	}
}

// crateLimits checks what applying would refuse: the same caps as the buckets_limits
// trigger, the link cap, and the per-build and per-day caps for crates made by the file.
func (b *builder) crateLimits() {
	t := b.st.CrateTotals
	if b.newCrateLnk > 0 && t.Links+b.newCrateLnk > contracts.MaxCrateLinksPerProject {
		b.problem("this would make %d crate links in the project; the limit is %d", t.Links+b.newCrateLnk, contracts.MaxCrateLinksPerProject)
	}
	n := len(b.newCrates)
	if n == 0 {
		return
	}
	if t.Project+n > contracts.MaxCratesPerProject {
		b.problem("this would make %d crates in the project; the limit is %d", t.Project+n, contracts.MaxCratesPerProject)
	}
	if t.Platform+n > contracts.MaxCratesPlatform {
		b.problem("the platform crate limit (%d) would be reached", contracts.MaxCratesPlatform)
	}
	quota := 0
	for _, c := range b.newCrates {
		quota += c.QuotaMB
	}
	if t.QuotaMB+quota > contracts.CratePlatformBudgetMB {
		b.problem("the crate storage budget (%d MB) would be exceeded", contracts.CratePlatformBudgetMB)
	}
	if n > contracts.MaxYmlCratesPerBuild {
		b.problem("modulo.yml would create %d new crates at once; the limit is %d. Declare fewer now and add the rest in a later push.", n, contracts.MaxYmlCratesPerBuild)
	}
	if t.YmlLast24h+n > contracts.MaxYmlCratesPerDay {
		b.problem("modulo.yml has already created %d crates in this project in the last 24 hours; the limit is %d. Try again later.", t.YmlLast24h, contracts.MaxYmlCratesPerDay)
	}
}

func (b *builder) finish() Plan {
	var items []contracts.PlanItem
	for _, g := range [][]contracts.PlanItem{b.problems, b.notes, b.dbCreates, b.crateCreates, b.appItems, b.linkItems, b.crateLinkItems, b.removes, b.deploys} {
		items = append(items, g...)
	}
	if len(items) > contracts.MaxPlanItems {
		items = []contracts.PlanItem{item(contracts.PlanProblem, "", "", fmt.Sprintf("the plan has more than %d items", contracts.MaxPlanItems))}
	}
	return Plan{Items: items}
}

// fieldValue is the text of one app field of a file entry (names and numbers only).
func fieldValue(a moduloyml.App, key string) string {
	switch key {
	case moduloyml.KeyRoot:
		return a.Root
	case moduloyml.KeyPort:
		return strconv.Itoa(a.Port)
	case moduloyml.KeyHealth:
		return a.Health
	case moduloyml.KeyHealthTimeout:
		return strconv.Itoa(a.HealthTimeout)
	case moduloyml.KeyMemory:
		return strconv.Itoa(a.Memory)
	case moduloyml.KeyCPU:
		return strconv.Itoa(a.CPU)
	case moduloyml.KeyReadOnly:
		return strconv.FormatBool(a.ReadOnly)
	case moduloyml.KeyDatabases:
		return joinNames(a.Databases)
	case moduloyml.KeyCrates:
		return joinNames(a.Crates)
	case moduloyml.KeyRelease:
		return a.Release
	case moduloyml.KeyReleaseTimeout:
		return strconv.Itoa(a.ReleaseTimeout)
	case moduloyml.KeyRollback:
		return a.Rollback
	}
	return ""
}

// currentValue is the same field of a stored app. The databases and crates fields
// are not stored on the app (links are planned separately).
func currentValue(a App, key string) string {
	switch key {
	case moduloyml.KeyRoot:
		return a.Root
	case moduloyml.KeyPort:
		return strconv.Itoa(a.Port)
	case moduloyml.KeyHealth:
		return a.Health
	case moduloyml.KeyHealthTimeout:
		return strconv.Itoa(a.HealthTimeout)
	case moduloyml.KeyMemory:
		return strconv.Itoa(a.Memory)
	case moduloyml.KeyCPU:
		return strconv.Itoa(a.CPU)
	case moduloyml.KeyReadOnly:
		return strconv.FormatBool(a.ReadOnly)
	case moduloyml.KeyRelease:
		return a.Release
	case moduloyml.KeyReleaseTimeout:
		return strconv.Itoa(a.ReleaseTimeout)
	case moduloyml.KeyRollback:
		return a.Rollback
	}
	return ""
}

// listField is a key whose value is a list of links, not a column of the app.
func listField(k string) bool { return k == moduloyml.KeyDatabases || k == moduloyml.KeyCrates }

// writtenFields lists every key the file wrote for an app, in the fixed order.
func writtenFields(fa moduloyml.App, cur *App) []contracts.PlanFieldChange {
	var out []contracts.PlanFieldChange
	for _, k := range contracts.ManagedFields {
		if !fa.Wrote(k) {
			continue
		}
		f := contracts.PlanFieldChange{Field: k, To: fieldValue(fa, k)}
		if cur != nil && !listField(k) {
			f.From = currentValue(*cur, k)
		}
		out = append(out, f)
	}
	return out
}

// changedFields lists the written keys of an owned app that differ, or that the
// file now owns for the first time.
func changedFields(fa moduloyml.App, cur App) []contracts.PlanFieldChange {
	managed := map[string]bool{}
	for _, m := range cur.Managed {
		managed[m] = true
	}
	var out []contracts.PlanFieldChange
	for _, k := range contracts.ManagedFields {
		if !fa.Wrote(k) || listField(k) {
			if fa.Wrote(k) && !managed[k] {
				out = append(out, contracts.PlanFieldChange{Field: k, To: fieldValue(fa, k)})
			}
			continue
		}
		from, to := currentValue(cur, k), fieldValue(fa, k)
		if from != to || !managed[k] {
			out = append(out, contracts.PlanFieldChange{Field: k, From: from, To: to})
		}
	}
	return out
}

// releasedFields lists the keys the app owned that the file no longer writes.
func releasedFields(fa moduloyml.App, cur App, ownedLinks, crateLinks []string) []contracts.PlanFieldChange {
	var out []contracts.PlanFieldChange
	managed := map[string]bool{}
	for _, m := range cur.Managed {
		managed[m] = true
	}
	for _, k := range contracts.ManagedFields {
		if !managed[k] || fa.Wrote(k) {
			continue
		}
		f := contracts.PlanFieldChange{Field: k}
		switch k {
		case moduloyml.KeyDatabases:
			f.From = joinNames(ownedLinks)
		case moduloyml.KeyCrates:
			f.From = joinNames(crateLinks)
		default:
			f.From = currentValue(cur, k)
		}
		out = append(out, f)
	}
	return out
}

// PushLockKey is the advisory-lock key that serialises everything deciding,
// superseding or inserting push requests for one project, repo and branch
// (db.LockPushDecision). The push handler and config_sync take it. change_apply
// does not: it runs under its own per-project apply lock and relies on the
// request row lock, the pending-push unique index and the ordering checks.
func PushLockKey(projectID string, repoID int64, branch string) string {
	return "modulo:push:" + projectID + ":" + strconv.FormatInt(repoID, 10) + ":" + branch
}
