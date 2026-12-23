package dbmgr

// modulo.yml in the build: create and link the databases a push of the
// production branch declares, with the caps from contracts/databases.go.
//
// Rules this file keeps:
//   - A repo without the file behaves exactly as before: no query, no log line.
//   - Everything is planned first and written in ONE transaction, so a failure
//     creates nothing. The transaction takes a per-project advisory lock, so two
//     builds of the same project (two apps, or a retry) cannot both create a
//     name, and the day cap cannot be raced.
//   - It never removes anything: a line that disappears only gets a log note.
//   - Failures are one plain line each. Nothing here prints a password, a URL or
//     the row's stored error text; names come from the validated file.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/ashis05/modulo/agent/internal/authz"
	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/agent/internal/moduloyml"
	"github.com/ashis05/modulo/contracts"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
)

// YmlApp is the app a build belongs to.
type YmlApp struct {
	ID               uuid.UUID
	ProjectID        uuid.UUID
	Slug             string
	RootDir          string
	ProductionBranch string
	// RepoID is the app's repo; it tells the build whether a version 2 file is
	// for a connected repo (only a note differs).
	RepoID int64
}

// YmlBuild is the build that read the file.
type YmlBuild struct {
	BuildID uuid.UUID
	// CommitSHA is the commit that was cloned.
	CommitSHA string
	// Branch is the branch that was cloned. Databases are only created when it
	// is the app's production branch (every build clones it today).
	Branch string
	// RequestedBy is set for a manual build. It then needs database.add to
	// create and database.link to link. A push has none.
	RequestedBy uuid.NullUUID
	// File is the config file name used in messages: modulo.yml or an older
	// name. ApplyModuloYml sets it; empty means modulo.yml.
	File string
}

// file is the config file name to show in messages.
func (b YmlBuild) file() string {
	if b.File == "" {
		return moduloyml.FileName
	}
	return b.File
}

// YmlResult is what a build prints and decides.
type YmlResult struct {
	// File is the config file the build used ("" when there was none).
	File string
	// Lines are plain build-log lines (created, linked, warnings, notes).
	Lines []string
	// Problems is non-empty when the build must fail; nothing was written.
	Problems []string
}

// YmlOffered converts the offered versions in contracts for the parser.
func YmlOffered() moduloyml.Offered {
	conv := func(v []string) []int {
		out := make([]int, 0, len(v))
		for _, s := range v {
			if n, err := strconv.Atoi(s); err == nil {
				out = append(out, n)
			}
		}
		return out
	}
	o := moduloyml.Offered{Postgres: conv(contracts.PostgresVersions), Redis: conv(contracts.RedisVersions)}
	if len(o.Postgres) > 0 {
		o.DefaultPostgres = o.Postgres[0]
	}
	if len(o.Redis) > 0 {
		o.DefaultRedis = o.Redis[0]
	}
	return o
}

// ApplyModuloYml is the whole build step: find modulo.yml in the checkout,
// parse it and call EnsureFromSpec. A missing file returns an empty result. It returns an error only for infrastructure faults (which retry like
// any build error); a bad file or a refusal is in Problems.
func ApplyModuloYml(ctx context.Context, pool *pgxpool.Pool, repoDir string, app YmlApp, b YmlBuild) (YmlResult, error) {
	f, found, err := moduloyml.Open(repoDir, app.RootDir)
	if errors.Is(err, moduloyml.ErrNotFound) {
		var res YmlResult
		if app.RootDir != "" && app.RootDir != "." {
			// The file sits at the repository root while the app builds a subfolder.
			if g, rootFound, rerr := moduloyml.Open(repoDir, ""); rerr == nil {
				_ = g.Close()
				res.Lines = append(res.Lines, fmt.Sprintf(
					"%s at the repository root is ignored: this app's root directory is `%s`. Put %s in that folder to use it.",
					rootFound.Name, app.RootDir, rootFound.Name))
			}
		}
		return res, nil
	}
	if err != nil {
		// Symlink, not a regular file, too large, unusable root: the file is the problem.
		name := found.Name
		if name == "" {
			name = moduloyml.FileName
		}
		return YmlResult{File: name, Problems: []string{name + ": " + strings.TrimPrefix(firstLineOf(err.Error()), "moduloyml: ")}}, nil
	}
	defer f.Close()
	b.File = found.Name
	data, rerr := io.ReadAll(io.LimitReader(f, moduloyml.MaxBytesV2+1))
	if rerr != nil {
		return YmlResult{File: found.Name, Problems: []string{found.Name + ": cannot read the file"}}, nil
	}
	// A version 2 file is not for the build: its settings come from the
	// connected repo's sync. The build never creates or links databases from it.
	if moduloyml.IsVersion2(data) {
		return v2Ignored(ctx, pool, app, found.Name)
	}
	spec, problems := moduloyml.ParseNamed(bytes.NewReader(data), YmlOffered(), found.Name)
	if len(problems) > 0 {
		res := YmlResult{File: found.Name}
		for _, p := range problems {
			res.Problems = append(res.Problems, p.String())
		}
		return res, nil
	}
	res, err := EnsureFromSpec(ctx, pool, app, spec, b)
	res.File = found.Name
	return res, err
}

// v2Ignored is the build's answer to a version 2 file: one plain log note, and
// nothing created or linked.
func v2Ignored(ctx context.Context, pool *pgxpool.Pool, app YmlApp, name string) (YmlResult, error) {
	res := YmlResult{File: name}
	connected := false
	if app.RepoID != 0 {
		var err error
		if connected, err = db.New(pool).ConfigSourceConnected(ctx, db.ConfigSourceConnectedParams{RepoID: app.RepoID, Branch: app.ProductionBranch}); err != nil {
			return res, fmt.Errorf("check connected repo: %w", err)
		}
	}
	if connected {
		res.Lines = append(res.Lines, name+" is version 2: its settings come from the connected "+name+", not from this build. Nothing was created or linked here.")
	} else {
		res.Lines = append(res.Lines, name+" is version 2: connect this repo in the panel to use it. It is ignored by this build.")
	}
	return res, nil
}

func firstLineOf(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}

func kindName(k string) string {
	if k == string(contracts.DatabaseRedis) {
		return "Redis"
	}
	return "Postgres"
}

// planned is one decided action for one declared database.
type planned struct {
	spec     moduloyml.DB
	existing *db.Database // nil: create
	link     bool         // needs a link row
}

// EnsureFromSpec creates and links the databases of a validated spec. It uses
// the same SQL as the panel's create (CreateDatabase, InsertDatabaseLink), so
// the limits trigger, the defaults and the link/env triggers are the same.
func EnsureFromSpec(ctx context.Context, pool *pgxpool.Pool, app YmlApp, spec moduloyml.Spec, b YmlBuild) (YmlResult, error) {
	var res YmlResult
	fn := b.file()
	if len(spec.Databases) == 0 {
		return res, nil
	}
	if b.Branch != "" && app.ProductionBranch != "" && b.Branch != app.ProductionBranch {
		res.Lines = append(res.Lines, fmt.Sprintf(
			"%s only creates databases for the production branch (%s); this build is of %s, so it is skipped.",
			fn, app.ProductionBranch, b.Branch))
		return res, nil
	}

	tx, err := pool.Begin(ctx)
	if err != nil {
		return res, fmt.Errorf("begin %s transaction: %w", fn, err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	q := db.New(tx)

	// One lock per project, taken before anything is read.
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, "modulo:yml-databases:"+app.ProjectID.String()); err != nil {
		return res, fmt.Errorf("lock project for %s: %w", fn, err)
	}

	rows, err := q.ListDatabasesForProject(ctx, app.ProjectID)
	if err != nil {
		return res, fmt.Errorf("list databases: %w", err)
	}
	bySlug := make(map[string]*db.Database, len(rows))
	for i := range rows {
		bySlug[rows[i].Slug] = &rows[i]
	}
	links, err := q.ListLinksForApp(ctx, app.ID)
	if err != nil {
		return res, fmt.Errorf("list links: %w", err)
	}
	linkByDB := map[uuid.UUID]db.ListLinksForAppRow{}
	linkByKey := map[string]db.ListLinksForAppRow{}
	for _, l := range links {
		linkByDB[l.ID] = l
		linkByKey[l.EnvKey] = l
	}
	envKeys, err := q.ListEnvKeysForApp(ctx, db.ListEnvKeysForAppParams{ProjectID: app.ProjectID, AppID: uuid.NullUUID{UUID: app.ID, Valid: true}})
	if err != nil {
		return res, fmt.Errorf("list env vars: %w", err)
	}
	envTaken := map[string]bool{}
	for _, e := range envKeys {
		envTaken[e.Key] = true
	}

	var plan []planned
	declared := map[string]bool{}
	newCount := 0
	for _, d := range spec.Databases {
		declared[d.Name] = true
		ver := strconv.Itoa(d.Version)
		p := planned{spec: d}
		ex := bySlug[d.Name]
		if ex == nil {
			if strings.Contains(d.Name, "--") {
				res.Problems = append(res.Problems, fmt.Sprintf("%s: database name `%s` cannot contain two hyphens in a row.", fn, d.Name))
				continue
			}
			newCount++
			p.link = true
		} else {
			p.existing = ex
			switch {
			case ex.Kind != d.Kind:
				res.Problems = append(res.Problems, fmt.Sprintf(
					"%s asks for `%s` as %s but it already exists as %s. Rename it in %s, or delete the old database on the Databases page.",
					fn, d.Name, kindName(d.Kind), kindName(ex.Kind), fn))
				continue
			case ex.Status == string(contracts.DatabaseDeleting):
				res.Problems = append(res.Problems, fmt.Sprintf(
					"Database `%s` is being deleted. Wait until it is gone, then push again.", d.Name))
				continue
			case ex.Status == string(contracts.DatabaseError):
				res.Problems = append(res.Problems, fmt.Sprintf(
					"Database `%s` is in an error state. Retry or delete it on the Databases page, then push again.", d.Name))
				continue
			}
			if ex.Version != ver {
				res.Lines = append(res.Lines, fmt.Sprintf(
					"Warning: %s asks for %s %s but `%s` is %s %s. Modulo does not upgrade databases yet. Linked as is.",
					fn, kindName(d.Kind), ver, d.Name, kindName(ex.Kind), ex.Version))
			}
			if l, ok := linkByDB[ex.ID]; ok {
				if l.EnvKey != d.Env {
					res.Lines = append(res.Lines, fmt.Sprintf(
						"`%s` is already linked as %s; %s asks for %s. Modulo does not change an existing link.", d.Name, l.EnvKey, fn, d.Env))
				} else {
					res.Lines = append(res.Lines, fmt.Sprintf("`%s` is already linked as %s.", d.Name, d.Env))
				}
				plan = append(plan, p)
				continue
			}
			p.link = true
		}
		if other, ok := linkByKey[d.Env]; ok && (p.existing == nil || other.ID != p.existing.ID) {
			res.Problems = append(res.Problems, fmt.Sprintf(
				"Variable %s is already set by database `%s` linked to this app. Choose another name with `env:` in %s.", d.Env, other.Slug, fn))
			continue
		}
		if envTaken[d.Env] {
			res.Problems = append(res.Problems, fmt.Sprintf(
				"An environment variable named %s already exists for this app. Choose another name with `env:` in %s, or delete the variable.", d.Env, fn))
			continue
		}
		plan = append(plan, p)
	}
	if newCount > contracts.MaxYmlDatabasesPerBuild {
		res.Problems = append(res.Problems, fmt.Sprintf(
			"%s would create %d new databases in one build; the limit is %d. Declare fewer now and add the rest in a later push.",
			fn, newCount, contracts.MaxYmlDatabasesPerBuild))
	}
	if newCount > 0 && len(res.Problems) == 0 {
		n, err := q.CountYmlDatabasesSince(ctx, db.CountYmlDatabasesSinceParams{ProjectID: app.ProjectID, Since: time.Now().Add(-24 * time.Hour)})
		if err != nil {
			return res, fmt.Errorf("count recent %s databases: %w", fn, err)
		}
		if int(n)+newCount > contracts.MaxYmlDatabasesPerDay {
			res.Problems = append(res.Problems, fmt.Sprintf(
				"%s has already created %d databases in this project in the last 24 hours; the limit is %d. Try again later, or create it on the Databases page.",
				fn, n, contracts.MaxYmlDatabasesPerDay))
		}
	}
	if len(res.Problems) == 0 {
		msg, err := ymlAuthorize(ctx, q, app, b, newCount > 0, linksNeeded(plan))
		if err != nil {
			return res, err
		}
		if msg != "" {
			res.Problems = append(res.Problems, msg)
		}
	}
	if len(res.Problems) > 0 {
		return res, nil // the deferred rollback leaves everything as it was
	}

	// Notes for links that came from an earlier config file and are no longer declared.
	for _, l := range links {
		if l.CreatedVia == string(contracts.DatabaseViaModuloYml) && !declared[l.Slug] {
			res.Lines = append(res.Lines, fmt.Sprintf("`%s` is linked but no longer in %s. Modulo does not remove it.", l.Slug, fn))
		}
	}

	// Writes.
	for _, p := range plan {
		d := p.spec
		target := p.existing
		if target == nil {
			def := contracts.DatabaseDefaultsFor(contracts.DatabaseKind(d.Kind))
			if err := SetNewDatabaseFamilies(ctx, tx); err != nil {
				return res, err
			}
			row, err := q.CreateDatabase(ctx, db.CreateDatabaseParams{
				ProjectID: app.ProjectID, Slug: d.Name, Kind: d.Kind, Version: strconv.Itoa(d.Version),
				MemoryMb: int32(def.MemoryMB), CpuMillis: int32(def.CPUMillis), DiskQuotaMb: int32(def.DiskQuotaMB),
				CreatedVia:  string(contracts.DatabaseViaModuloYml),
				SourceAppID: uuid.NullUUID{UUID: app.ID, Valid: true},
			})
			if err != nil {
				return ymlWriteFailure(res, fn, err, "create `"+d.Name+"`")
			}
			target = &row
			payload, _ := json.Marshal(contracts.DatabasePayload{DatabaseID: row.ID.String()})
			if _, err := q.InsertJobForDatabaseIfNone(ctx, db.InsertJobForDatabaseIfNoneParams{
				Type: string(contracts.JobDatabaseCreate), Payload: payload,
				ProjectID: uuid.NullUUID{UUID: app.ProjectID, Valid: true},
				// No requester: the agent accepts this only for created_via = 'modulo_yml' with a source app.
			}); err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return res, fmt.Errorf("queue database_create: %w", err)
			}
			if err := ymlAudit(ctx, q, app, b, "database.created", row, d.Env); err != nil {
				return res, err
			}
			res.Lines = append(res.Lines, fmt.Sprintf(
				"Created database `%s` (%s %s). It is starting; the deploy waits for it.", d.Name, kindName(d.Kind), row.Version))
		}
		if p.link {
			if _, err := q.InsertDatabaseLink(ctx, db.InsertDatabaseLinkParams{
				DatabaseID: target.ID, AppID: app.ID, ProjectID: app.ProjectID, EnvKey: d.Env,
			}); err != nil {
				return ymlWriteFailure(res, fn, err, "link `"+d.Name+"`")
			}
			if p.existing != nil {
				if err := ymlAudit(ctx, q, app, b, "database.linked", *target, d.Env); err != nil {
					return res, err
				}
			}
			res.Lines = append(res.Lines, fmt.Sprintf("Linked `%s` to this app as %s.", d.Name, d.Env))
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return res, fmt.Errorf("commit %s: %w", fn, err)
	}
	return res, nil
}

func linksNeeded(plan []planned) bool {
	for _, p := range plan {
		if p.link {
			return true
		}
	}
	return false
}

// ymlAuthorize applies the role check for a manual build: a push has no
// requester and is limited by the caps instead.
func ymlAuthorize(ctx context.Context, q *db.Queries, app YmlApp, b YmlBuild, creates, links bool) (string, error) {
	if !b.RequestedBy.Valid || (!creates && !links) {
		return "", nil
	}
	access, err := authz.CheckSignIn(ctx, q, b.RequestedBy.UUID)
	if err != nil {
		return "", err
	}
	if access != authz.AccessAllowed {
		return fmt.Sprintf("The person who started this build is blocked or no longer allowed to use Modulo, so %s cannot create or link databases.", b.file()), nil
	}
	role, admin := "", false
	m, err := q.GetMembershipRole(ctx, db.GetMembershipRoleParams{ProjectID: app.ProjectID, UserID: b.RequestedBy.UUID})
	switch {
	case err == nil:
		role, admin = m.Role, m.IsPlatformAdmin
	case errors.Is(err, pgx.ErrNoRows):
		if a, aerr := q.IsPlatformAdmin(ctx, b.RequestedBy.UUID); aerr == nil {
			admin = a
		}
	}
	if creates && !authz.Allowed(role, admin, "database.add") {
		return fmt.Sprintf("The person who started this build may not create databases here (needs the developer role), so %s cannot create them.", b.file()), nil
	}
	if links && !authz.Allowed(role, admin, "database.link") {
		return fmt.Sprintf("The person who started this build may not link databases here (needs the developer role), so %s cannot link them.", b.file()), nil
	}
	return "", nil
}

func ymlAudit(ctx context.Context, q *db.Queries, app YmlApp, b YmlBuild, action string, row db.Database, env string) error {
	meta := map[string]string{
		"via": string(contracts.DatabaseViaModuloYml), "app": app.ID.String(), "app_slug": app.Slug,
		"build_id": b.BuildID.String(), "commit_sha": b.CommitSHA,
		"slug": row.Slug, "kind": row.Kind, "version": row.Version, "env_key": env,
	}
	mb, _ := json.Marshal(meta)
	if err := q.InsertAudit(ctx, db.InsertAuditParams{
		ProjectID: uuid.NullUUID{UUID: app.ProjectID, Valid: true},
		Action:    action, Target: pgtype.Text{String: row.Slug, Valid: true}, Metadata: mb,
	}); err != nil {
		return fmt.Errorf("write audit entry: %w", err)
	}
	return nil
}

// ymlWriteFailure turns a refusal from the database (the limits trigger, the
// link and env triggers, a CHECK) into one plain problem line. Anything else is
// an infrastructure fault and is returned as an error, so the build retries.
// The messages shown are the fixed texts of our own triggers, never row data.
func ymlWriteFailure(res YmlResult, fn string, err error, what string) (YmlResult, error) {
	var pe *pgconn.PgError
	if errors.As(err, &pe) {
		switch pe.Code {
		case "23514": // check_violation: our limits trigger raises fixed texts
			msg := "a limit was reached"
			if strings.HasPrefix(pe.Message, "database ") && (strings.HasSuffix(pe.Message, "reached") || strings.HasSuffix(pe.Message, "exhausted")) {
				msg = pe.Message
			}
			return YmlResult{Problems: []string{fmt.Sprintf("%s could not %s: %s. Free some space on the Databases page, then push again.", fn, what, msg)}}, nil
		case "23505": // unique_violation: a variable or link name taken in the meantime
			return YmlResult{Problems: []string{fmt.Sprintf("%s could not %s: that name or variable is already in use.", fn, what)}}, nil
		}
	}
	return res, fmt.Errorf("%s %s: %w", fn, what, err)
}
