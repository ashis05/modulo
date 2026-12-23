package changeapply

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/ashis05/modulo/agent/internal/configplan"
	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/agent/internal/dbmgr"
	"github.com/ashis05/modulo/agent/internal/moduloyml"
	"github.com/ashis05/modulo/agent/internal/queue"
	"github.com/ashis05/modulo/contracts"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
)

const (
	reasonPlanChanged  = "The project changed since this was requested, so nothing was applied. Review the new plan and approve again."
	reasonSuperseded   = "A newer push replaced this request."
	reasonDisconnected = "The repository was disconnected from modulo.yml while this was waiting, so nothing was applied."
	reasonStale        = "A newer push was already applied, so this older one was dropped."
	reasonFileUnusable = "modulo.yml cannot be read at this commit, so nothing was applied."
	reasonNeedChoice   = "A removed app has no choice (delete or keep), so nothing was applied."
	reasonNameTaken    = "An app name or variable in the file was taken meanwhile, so nothing was applied."
	reasonLimit        = "A limit was reached, so nothing was applied."
	reasonChangedAgain = "An app or link changed while this was being applied, so nothing was applied."
)

// File is what a reader finds in modulo.yml at one commit of a connected repo.
// Exactly one of Spec, Version1, Missing and Problems says what it is.
type File struct {
	Spec     *moduloyml.SpecV2 // a valid version 2 file
	Version1 bool              // a valid version 1 file (read during builds, not by this job)
	Missing  bool              // no file at the repository root
	Problems []string          // the file is invalid (never applied)
}

// FileReader reads modulo.yml at the repository root at one commit, with the
// same code the config_sync job uses (symlinks and special files refused).
type FileReader interface {
	ReadFile(ctx context.Context, repoID int64, branch, commitSHA string) (File, error)
}

// refusal is a request that cannot be applied, with the plain reason to show.
// It rolls the apply transaction back; the request is then failed in a new one.
type refusal struct{ reason string }

func (r *refusal) Error() string { return r.reason }

// ErrBranchMoved is what a FileReader returns when the request's commit can no
// longer be fetched because the branch has moved on.
var ErrBranchMoved = errors.New("branch moved")

// errSourceChanged: the repo was connected or disconnected while the file was
// being read. Nothing was written; the apply starts again.
var errSourceChanged = errors.New("the config source changed while reading the file")

// applyPush applies a push request.
//
// Order of work, and what a crash leaves behind:
//
//  1. Read the file at the request's commit, outside any lock or transaction
//     (the commit never changes, so a retry reads the same bytes). A crash
//     leaves nothing.
//  2. ONE transaction takes the project locks, re-checks the approver, rebuilds
//     the plan and compares hashes, then writes databases, apps, links, removals,
//     builds and their jobs, marks the request applied and audits each change.
//     Databases come first and links before builds, and nothing is visible until
//     the single commit, so a build can never start before the databases it
//     needs are linked. A crash anywhere before the commit rolls everything back
//     (the request stays applying and the queue retries the job); a crash after
//     it leaves the request applied and a retry does nothing.
//  3. After the commit only queued jobs remain: database_create (provisions the
//     container), build, delete_app. Each is safe to retry on its own.
func (s *Service) applyPush(ctx context.Context, job db.Job, p contracts.ChangeApplyPayload, loaded db.ChangeRequest) error {
	for attempt := 0; attempt < 3; attempt++ {
		source := uuid.Nil
		var file File
		if src, err := s.q.GetConfigSourceForRepo(ctx, db.GetConfigSourceForRepoParams{ProjectID: loaded.ProjectID, RepoID: loaded.RepoID.Int64}); err == nil {
			if src.Branch == loaded.Branch.String {
				source = src.ID
			}
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("load config source: %w", err)
		}
		if source != uuid.Nil {
			if s.Files == nil {
				return queue.Permanent(errors.New("no modulo.yml reader is configured"))
			}
			var err error
			if file, err = s.Files.ReadFile(ctx, loaded.RepoID.Int64, loaded.Branch.String, loaded.CommitSha.String); errors.Is(err, ErrBranchMoved) {
				return s.failStandalone(ctx, loaded.ID, reasonBranchMoved)
			} else if err != nil {
				return fmt.Errorf("read modulo.yml: %w", err)
			}
		}
		err := s.pushTx(ctx, job, p, loaded, source, file)
		var ref *refusal
		switch {
		case err == nil:
			return nil
		case errors.Is(err, errSourceChanged):
			continue
		case errors.As(err, &ref):
			return s.failStandalone(ctx, loaded.ID, ref.reason)
		}
		return err
	}
	return errors.New("the config source kept changing while applying")
}

// failStandalone fails the request in its own short transaction (the apply
// transaction was rolled back).
func (s *Service) failStandalone(ctx context.Context, id uuid.UUID, reason string) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	q := s.q.WithTx(tx)
	req, err := q.LockChangeRequest(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("lock change request: %w", err)
	}
	if err := s.failRequest(ctx, q, req, reason); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (s *Service) pushTx(ctx context.Context, job db.Job, p contracts.ChangeApplyPayload, loaded db.ChangeRequest, preparedSource uuid.UUID, file File) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	q := s.q.WithTx(tx)

	// Lock order: apply lock, then the modulo.yml database lock (the one
	// EnsureFromSpec takes), always in this order.
	if err := lockProject(ctx, tx, loaded.ProjectID); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, dbmgr.YmlProjectLockKey(loaded.ProjectID)); err != nil {
		return fmt.Errorf("lock project databases: %w", err)
	}
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, ymlCratesLockKey(loaded.ProjectID)); err != nil {
		return fmt.Errorf("lock project crates: %w", err)
	}
	req, skip, fail, err := s.preflight(ctx, q, job, p, loaded.ID)
	if err != nil {
		return err
	}
	if skip {
		return nil
	}
	finish := func(reason string) error {
		if reason != "" {
			if err := s.failRequest(ctx, q, req, reason); err != nil {
				return err
			}
		}
		return tx.Commit(ctx)
	}
	if fail != "" {
		return finish(fail)
	}
	if err := s.stage("locked"); err != nil {
		return err
	}

	// The source as it is now. A repo connected or disconnected while the file was read starts over.
	source := uuid.Nil
	if src, err := q.GetConfigSourceForRepo(ctx, db.GetConfigSourceForRepoParams{ProjectID: req.ProjectID, RepoID: req.RepoID.Int64}); err == nil {
		if src.Branch == req.Branch.String {
			source = src.ID
		}
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("load config source: %w", err)
	}
	if source != preparedSource {
		return errSourceChanged
	}

	// The repo was disconnected while this waited: a plan with file items cannot
	// be applied without its source. End it cleanly, change nothing, build nothing.
	if source == uuid.Nil && storedPlanHasFileItems(req.Plan) {
		return finish(reasonDisconnected)
	}

	// A newer push already went through: never run an older file over it.
	if newer, err := q.NewerPushRequestExists(ctx, req.ID); err != nil {
		return fmt.Errorf("check newer push: %w", err)
	} else if newer {
		if _, err := q.SupersedeApplyingRequest(ctx, db.SupersedeApplyingRequestParams{ID: req.ID, Error: reasonStale}); err != nil {
			return fmt.Errorf("supersede: %w", err)
		}
		return tx.Commit(ctx)
	}

	// Rebuild the plan from the file and the state as it is under the lock.
	st, err := configplan.LoadState(ctx, q, req.ProjectID, req.RepoID.Int64, req.Branch.String, source)
	if err != nil {
		return err
	}
	var spec *moduloyml.SpecV2
	if source != uuid.Nil {
		if len(file.Problems) > 0 || (file.Spec == nil && !file.Version1 && !file.Missing) {
			return finish(reasonFileUnusable)
		}
		spec = file.Spec
		st.FileVersion1 = file.Version1
	}
	plan := configplan.Build(spec, st)
	newHash := plan.Hash(req.CommitSha.String)

	direct := isDirect(req)
	if newHash != req.PlanHash {
		if !direct {
			// Never apply a plan the approver did not see.
			return s.planChanged(ctx, tx, q, req, plan, newHash)
		}
		// An admin's own push saw no plan: record the one that is applied.
		if _, err := q.SetChangeRequestPlan(ctx, db.SetChangeRequestPlanParams{ID: req.ID, Plan: plan.JSON(), PlanHash: newHash}); err != nil {
			return fmt.Errorf("record plan: %w", err)
		}
		req.PlanHash = newHash
	}
	if plan.HasProblem() {
		return &refusal{reason: shortProblem(plan)}
	}
	if err := s.stage("planned"); err != nil {
		return err
	}

	if err := s.writePlan(ctx, tx, q, req, source, spec, plan, direct); err != nil {
		return err
	}
	if err := s.stage("written"); err != nil {
		return err
	}
	n, err := q.FinishChangeRequest(ctx, req.ID)
	if err != nil {
		return fmt.Errorf("mark applied: %w", err)
	}
	if n != 1 {
		return errors.New("change request left applying while it was locked")
	}
	if err := s.audit(ctx, q, req, "change.apply", map[string]any{"items": len(plan.Items), "direct": direct}); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func shortProblem(plan configplan.Plan) string {
	ps := plan.Problems()
	if len(ps) == 0 {
		return reasonBadRequest
	}
	msg := "The plan has a problem, so nothing was applied: " + ps[0]
	if len(msg) > 400 {
		msg = msg[:400]
	}
	return msg
}

// planChanged returns an approved request to pending with the plan it would
// have now, or supersedes it when a newer push request is already pending.
func (s *Service) planChanged(ctx context.Context, tx pgx.Tx, q *db.Queries, req db.ChangeRequest, plan configplan.Plan, newHash string) error {
	pending, err := q.PendingPushExists(ctx, req.ID)
	if err != nil {
		return fmt.Errorf("check pending push: %w", err)
	}
	if !pending {
		// The unique index on pending pushes decides a race: inside a savepoint, so
		// losing it only falls through to superseded.
		sp, err := tx.Begin(ctx)
		if err != nil {
			return fmt.Errorf("savepoint: %w", err)
		}
		_, uerr := q.WithTx(sp).ReturnChangeRequestToPending(ctx, db.ReturnChangeRequestToPendingParams{
			ID: req.ID, Plan: plan.JSON(), PlanHash: newHash, Error: reasonPlanChanged,
		})
		if uerr == nil {
			if err := sp.Commit(ctx); err != nil {
				return fmt.Errorf("release savepoint: %w", err)
			}
			if err := s.audit(ctx, q, req, "change.replanned", nil); err != nil {
				return err
			}
			return tx.Commit(ctx)
		}
		_ = sp.Rollback(ctx)
		var pe *pgconn.PgError
		if !errors.As(uerr, &pe) || pe.Code != "23505" {
			return fmt.Errorf("return to pending: %w", uerr)
		}
	}
	if _, err := q.SupersedeApplyingRequest(ctx, db.SupersedeApplyingRequestParams{ID: req.ID, Error: reasonSuperseded}); err != nil {
		return fmt.Errorf("supersede: %w", err)
	}
	if err := s.audit(ctx, q, req, "change.superseded", nil); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// ymlCratesLockKey serialises the crates a modulo.yml creates in one project, so the
// per-day cap and the name checks cannot be raced. Taken after the apply lock and the
// databases lock, always in this order.
func ymlCratesLockKey(projectID uuid.UUID) string {
	return "modulo:yml-crates:" + projectID.String()
}

// decision is decision_input.
type decision struct {
	Removals map[string]string `json:"removals"`
}

// writePlan writes every item of an approved, problem-free plan.
func (s *Service) writePlan(ctx context.Context, tx pgx.Tx, q *db.Queries, req db.ChangeRequest, source uuid.UUID, spec *moduloyml.SpecV2, plan configplan.Plan, direct bool) error {
	approver := req.DecidedBy
	projectRef := uuid.NullUUID{UUID: req.ProjectID, Valid: true}
	var dec decision
	_ = json.Unmarshal(req.DecisionInput, &dec)

	specApps := map[string]moduloyml.App{}
	specDBs := map[string]moduloyml.DB{}
	specCrates := map[string]moduloyml.Crate{}
	// firstApp names the first app (by name) that lists a crate: it becomes the crate's
	// source_app_id, which lets the agent finish create and link jobs that have no
	// requester (cratemgr.ymlSystemJob).
	firstApp := map[string]string{}
	if spec != nil {
		for _, a := range spec.Apps {
			specApps[a.Name] = a
		}
		for _, d := range spec.Databases {
			specDBs[d.Name] = d
		}
		for _, c := range spec.Crates {
			specCrates[c.Name] = c
		}
		names := make([]string, 0, len(spec.Apps))
		for _, a := range spec.Apps {
			names = append(names, a.Name)
		}
		sort.Strings(names)
		for _, n := range names {
			for _, c := range specApps[n].Crates {
				if _, seen := firstApp[c]; !seen {
					firstApp[c] = n
				}
			}
		}
	}
	if spec == nil {
		for _, it := range plan.Items {
			switch it.Type {
			case contracts.PlanAppDeploy, contracts.PlanNote:
			default:
				return &refusal{reason: reasonBadRequest} // file items need a file
			}
		}
	}

	// Removal choices first, so a missing one refuses before anything is written.
	choices := map[string]string{}
	for _, it := range plan.Items {
		if it.Type != contracts.PlanAppRemove {
			continue
		}
		c := "delete" // an admin's own push is a delete
		if !direct {
			c = dec.Removals[it.App]
			if c != "delete" && c != "keep" {
				return &refusal{reason: reasonNeedChoice}
			}
		}
		choices[it.App] = c
	}

	// 1. Databases. The same SQL and caps as modulo.yml in a build.
	for _, it := range plan.Items {
		if it.Type != contracts.PlanDatabaseCreate {
			continue
		}
		d, ok := specDBs[it.Database]
		if !ok {
			return &refusal{reason: reasonBadRequest}
		}
		def := contracts.DatabaseDefaultsFor(contracts.DatabaseKind(d.Kind))
		if err := dbmgr.SetNewDatabaseFamilies(ctx, tx); err != nil {
			return err
		}
		row, err := q.CreateDatabase(ctx, db.CreateDatabaseParams{
			ProjectID: req.ProjectID, Slug: d.Name, Kind: d.Kind, Version: strconv.Itoa(d.Version),
			MemoryMb: int32(def.MemoryMB), CpuMillis: int32(def.CPUMillis), DiskQuotaMb: int32(def.DiskQuotaMB),
			CreatedVia: string(contracts.DatabaseViaModuloYml), CreatedBy: approver,
		})
		if err != nil {
			return writeFailure(err, "create database")
		}
		payload, _ := json.Marshal(contracts.DatabasePayload{DatabaseID: row.ID.String()})
		if _, err := q.InsertJobForDatabaseIfNone(ctx, db.InsertJobForDatabaseIfNoneParams{
			Type: string(contracts.JobDatabaseCreate), Payload: payload, ProjectID: projectRef, RequestedBy: approver,
		}); err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("queue database_create: %w", err)
		}
		if err := s.audit(ctx, q, req, "config.database_create", map[string]any{"database": d.Name, "kind": d.Kind, "version": d.Version}); err != nil {
			return err
		}
	}
	if err := s.stage("databases"); err != nil {
		return err
	}

	// 2. Apps: one write per app, whatever mix of create, adopt, update and release says.
	type appWrite struct{ create, adopt bool }
	writes := map[string]*appWrite{}
	var order []string
	for _, it := range plan.Items {
		switch it.Type {
		case contracts.PlanAppCreate, contracts.PlanAppAdopt, contracts.PlanAppUpdate, contracts.PlanFieldRelease:
			w := writes[it.App]
			if w == nil {
				w = &appWrite{}
				writes[it.App] = w
				order = append(order, it.App)
			}
			w.create = w.create || it.Type == contracts.PlanAppCreate
			w.adopt = w.adopt || it.Type == contracts.PlanAppAdopt
		}
	}
	appIDs := map[string]uuid.UUID{}
	for _, name := range order {
		fa, ok := specApps[name]
		if !ok {
			return &refusal{reason: reasonBadRequest}
		}
		w := writes[name]
		if w.create {
			id, err := q.InsertConfigApp(ctx, db.InsertConfigAppParams{
				ProjectID: req.ProjectID, Slug: name, RepoID: req.RepoID.Int64, ProductionBranch: req.Branch.String,
				RootDir: fa.Root, Port: int32(fa.Port), CpuMillis: int32(fa.CPU), MemoryMb: int32(fa.Memory),
				HealthPath:           pgtype.Text{String: fa.Health, Valid: fa.Health != ""},
				HealthTimeoutSeconds: int32(fa.HealthTimeout), ReadOnlyRootfs: fa.ReadOnly,
				CreatedBy: approver, ConfigSourceID: uuid.NullUUID{UUID: source, Valid: true}, ManagedFields: append([]string{}, fa.Written...),
			})
			if err != nil {
				return writeFailure(err, "create app")
			}
			appIDs[name] = id
			if err := s.applyRelease(ctx, q, id, req.ProjectID, fa); err != nil {
				return err
			}
		} else {
			cur, err := q.GetConfigAppBySlug(ctx, db.GetConfigAppBySlugParams{ProjectID: req.ProjectID, Slug: name})
			if err != nil {
				if errors.Is(err, pgx.ErrNoRows) {
					return &refusal{reason: reasonChangedAgain}
				}
				return fmt.Errorf("load app: %w", err)
			}
			params := db.UpdateConfigAppParams{
				ID: cur.ID, ProjectID: req.ProjectID, RepoID: req.RepoID.Int64, ProductionBranch: req.Branch.String,
				ConfigSourceID: uuid.NullUUID{UUID: source, Valid: true}, ManagedFields: append([]string{}, fa.Written...),
			}
			if !w.adopt {
				params.ExpectSource = uuid.NullUUID{UUID: source, Valid: true}
			}
			if fa.Wrote(moduloyml.KeyRoot) {
				params.RootDir = pgtype.Text{String: fa.Root, Valid: true}
			}
			if fa.Wrote(moduloyml.KeyPort) {
				params.Port = pgtype.Int4{Int32: int32(fa.Port), Valid: true}
			}
			if fa.Wrote(moduloyml.KeyCPU) {
				params.CpuMillis = pgtype.Int4{Int32: int32(fa.CPU), Valid: true}
			}
			if fa.Wrote(moduloyml.KeyMemory) {
				params.MemoryMb = pgtype.Int4{Int32: int32(fa.Memory), Valid: true}
			}
			if fa.Wrote(moduloyml.KeyHealth) && fa.Health != "" {
				params.HealthPath = pgtype.Text{String: fa.Health, Valid: true}
			}
			if fa.Wrote(moduloyml.KeyHealthTimeout) {
				params.HealthTimeoutSeconds = pgtype.Int4{Int32: int32(fa.HealthTimeout), Valid: true}
			}
			if fa.Wrote(moduloyml.KeyReadOnly) {
				params.ReadOnlyRootfs = pgtype.Bool{Bool: fa.ReadOnly, Valid: true}
			}
			n, err := q.UpdateConfigApp(ctx, params)
			if err != nil {
				return writeFailure(err, "update app")
			}
			if n != 1 {
				return &refusal{reason: reasonChangedAgain}
			}
			appIDs[name] = cur.ID
			if err := s.applyRelease(ctx, q, cur.ID, req.ProjectID, fa); err != nil {
				return err
			}
		}
	}
	for _, it := range plan.Items {
		switch it.Type {
		case contracts.PlanAppCreate, contracts.PlanAppAdopt, contracts.PlanAppUpdate, contracts.PlanFieldRelease:
			names := make([]string, 0, len(it.Fields))
			for _, f := range it.Fields {
				names = append(names, f.Field)
			}
			if err := s.audit(ctx, q, req, "config."+string(it.Type), map[string]any{"app": it.App, "fields": strings.Join(names, ",")}); err != nil {
				return err
			}
		}
	}
	if err := s.stage("apps"); err != nil {
		return err
	}

	// 2b. Crates the file declares and the project does not have. Same caps as the
	// buckets_limits trigger (which refuses what the planner missed). The agent makes the
	// Garage bucket and every key later, from the queued crate_create job.
	for _, it := range plan.Items {
		if it.Type != contracts.PlanCrateCreate {
			continue
		}
		c, ok := specCrates[it.Crate]
		if !ok {
			return &refusal{reason: reasonBadRequest}
		}
		var source uuid.NullUUID
		if an := firstApp[c.Name]; an != "" {
			if id, ok := appIDs[an]; ok {
				source = uuid.NullUUID{UUID: id, Valid: true}
			} else if a, err := q.GetConfigAppBySlug(ctx, db.GetConfigAppBySlugParams{ProjectID: req.ProjectID, Slug: an}); err == nil {
				source = uuid.NullUUID{UUID: a.ID, Valid: true}
			}
		}
		id, err := q.InsertConfigBucket(ctx, db.InsertConfigBucketParams{
			ProjectID: req.ProjectID, Slug: c.Name, QuotaMb: int32(c.QuotaMB), SourceAppID: source, CreatedBy: approver,
		})
		if err != nil {
			return writeFailure(err, "create crate")
		}
		payload, _ := json.Marshal(contracts.CratePayload{CrateID: id.String()})
		if _, err := q.InsertJobForBucketIfNone(ctx, db.InsertJobForBucketIfNoneParams{
			Type: string(contracts.JobCrateCreate), Payload: payload, ProjectID: projectRef, RequestedBy: approver,
		}); err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("queue crate_create: %w", err)
		}
		if err := s.audit(ctx, q, req, "config.crate_create", map[string]any{"crate": c.Name, "quota_mb": c.QuotaMB}); err != nil {
			return err
		}
	}
	if err := s.stage("crates"); err != nil {
		return err
	}

	// 3. Links. Both sides are looked up inside this project only.
	lookupApp := func(name string) (db.GetConfigAppBySlugRow, error) {
		a, err := q.GetConfigAppBySlug(ctx, db.GetConfigAppBySlugParams{ProjectID: req.ProjectID, Slug: name})
		if errors.Is(err, pgx.ErrNoRows) {
			return a, &refusal{reason: reasonChangedAgain}
		}
		if err != nil {
			return a, fmt.Errorf("load app: %w", err)
		}
		return a, nil
	}
	lookupDB := func(name string) (db.Database, error) {
		d, err := q.GetDatabaseBySlug(ctx, db.GetDatabaseBySlugParams{ProjectID: req.ProjectID, Slug: name})
		if errors.Is(err, pgx.ErrNoRows) {
			return d, &refusal{reason: reasonChangedAgain}
		}
		if err != nil {
			return d, fmt.Errorf("load database: %w", err)
		}
		return d, nil
	}
	for _, it := range plan.Items {
		switch it.Type {
		case contracts.PlanDatabaseLink, contracts.PlanLinkRelease:
			a, err := lookupApp(it.App)
			if err != nil {
				return err
			}
			d, err := lookupDB(it.Database)
			if err != nil {
				return err
			}
			if a.Status != string(contracts.AppActive) {
				return &refusal{reason: reasonChangedAgain}
			}
			if it.Type == contracts.PlanDatabaseLink {
				env := ""
				if len(it.Fields) > 0 {
					env = it.Fields[0].To
				}
				if _, err := q.InsertConfigLink(ctx, db.InsertConfigLinkParams{
					DatabaseID: d.ID, AppID: a.ID, ProjectID: req.ProjectID, EnvKey: env, CreatedBy: approver,
					ConfigSourceID: uuid.NullUUID{UUID: source, Valid: true},
				}); err != nil {
					return writeFailure(err, "link database")
				}
			} else if _, err := q.ReleaseConfigLink(ctx, db.ReleaseConfigLinkParams{
				AppID: a.ID, DatabaseID: d.ID, ProjectID: req.ProjectID, ConfigSourceID: uuid.NullUUID{UUID: source, Valid: true},
			}); err != nil {
				return fmt.Errorf("release link: %w", err)
			}
			if err := s.audit(ctx, q, req, "config."+string(it.Type), map[string]any{"app": it.App, "database": it.Database}); err != nil {
				return err
			}
		}
	}
	// 3b. Crate links: a pending row and a crate_link job. A release is a record only:
	// a link is never removed by a file, and ownership lives in apps.managed_fields.
	for _, it := range plan.Items {
		if it.Type != contracts.PlanCrateLink && it.Type != contracts.PlanCrateLinkRelease {
			continue
		}
		a, err := lookupApp(it.App)
		if err != nil {
			return err
		}
		if a.Status != string(contracts.AppActive) {
			return &refusal{reason: reasonChangedAgain}
		}
		if it.Type == contracts.PlanCrateLinkRelease {
			if err := s.audit(ctx, q, req, "config.crate_link_release", map[string]any{"app": it.App, "crate": it.Crate}); err != nil {
				return err
			}
			continue
		}
		c, ok := specCrates[it.Crate]
		if !ok {
			return &refusal{reason: reasonBadRequest}
		}
		bk, err := q.GetBucketBySlug(ctx, db.GetBucketBySlugParams{ProjectID: req.ProjectID, Slug: it.Crate})
		if errors.Is(err, pgx.ErrNoRows) {
			return &refusal{reason: reasonChangedAgain}
		}
		if err != nil {
			return fmt.Errorf("load crate: %w", err)
		}
		linkID, err := q.InsertConfigBucketLink(ctx, db.InsertConfigBucketLinkParams{
			BucketID: bk.ID, AppID: a.ID, ProjectID: req.ProjectID, EnvPrefix: c.EnvPrefix, CreatedBy: approver,
		})
		if err != nil {
			return writeFailure(err, "link crate")
		}
		payload, _ := json.Marshal(contracts.CrateLinkPayload{LinkID: linkID.String()})
		if _, err := q.InsertJobForBucketIfNone(ctx, db.InsertJobForBucketIfNoneParams{
			Type: string(contracts.JobCrateLink), Payload: payload, ProjectID: projectRef, RequestedBy: approver,
		}); err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("queue crate_link: %w", err)
		}
		if err := s.audit(ctx, q, req, "config.crate_link", map[string]any{"app": it.App, "crate": it.Crate, "env_prefix": c.EnvPrefix}); err != nil {
			return err
		}
	}
	if err := s.stage("links"); err != nil {
		return err
	}

	// 4. Removals: only apps this source owns. keep releases; delete goes through
	// the existing delete_app job. A database is never touched.
	for _, it := range plan.Items {
		if it.Type != contracts.PlanAppRemove {
			continue
		}
		a, err := lookupApp(it.App)
		if err != nil {
			return err
		}
		if !a.ConfigSourceID.Valid || a.ConfigSourceID.UUID != source {
			return &refusal{reason: reasonChangedAgain} // not (or no longer) owned by this file
		}
		srcRef := uuid.NullUUID{UUID: source, Valid: true}
		if choices[it.App] == "keep" {
			if _, err := q.ReleaseConfigLinksForApp(ctx, db.ReleaseConfigLinksForAppParams{AppID: a.ID, ProjectID: req.ProjectID, ConfigSourceID: srcRef}); err != nil {
				return fmt.Errorf("release links: %w", err)
			}
			if _, err := q.ReleaseConfigApp(ctx, db.ReleaseConfigAppParams{ID: a.ID, ProjectID: req.ProjectID, ConfigSourceID: srcRef}); err != nil {
				return fmt.Errorf("release app: %w", err)
			}
			if err := s.audit(ctx, q, req, "config.app_keep", map[string]any{"app": it.App}); err != nil {
				return err
			}
			continue
		}
		n, err := q.MarkConfigAppDeleting(ctx, db.MarkConfigAppDeletingParams{ID: a.ID, ProjectID: req.ProjectID, ConfigSourceID: srcRef})
		if err != nil {
			return fmt.Errorf("mark app deleting: %w", err)
		}
		if n == 0 {
			continue // already being deleted: nothing more to do
		}
		payload, _ := json.Marshal(contracts.DeleteAppPayload{AppID: a.ID.String()})
		if _, err := q.InsertJob(ctx, db.InsertJobParams{Type: string(contracts.JobDeleteApp), Payload: payload, ProjectID: projectRef, RequestedBy: approver}); err != nil {
			return fmt.Errorf("queue delete_app: %w", err)
		}
		if err := s.audit(ctx, q, req, "config.app_remove", map[string]any{"app": it.App}); err != nil {
			return err
		}
	}
	if err := s.stage("removals"); err != nil {
		return err
	}

	// 5. Builds, last: every database an app needs is created and linked above.
	sha := req.CommitSha
	for _, it := range plan.Items {
		if it.Type != contracts.PlanAppDeploy {
			continue
		}
		a, err := lookupApp(it.App)
		if err != nil {
			return err
		}
		if a.Status != string(contracts.AppActive) || a.RepoID != req.RepoID.Int64 || a.ProductionBranch != req.Branch.String {
			continue
		}
		// No "already built" check: an approved or direct request builds every
		// app even at a commit that was built before (a newly connected repo, a
		// changed root, a new database, a force push back). Applying is once-only
		// through the request row.
		bid, err := q.InsertBuildForChange(ctx, db.InsertBuildForChangeParams{
			AppID: a.ID, CommitSha: sha, CommitMessage: req.CommitMessage.String, Trigger: "push",
			RequestedBy: approver, ChangeRequestID: uuid.NullUUID{UUID: req.ID, Valid: true},
		})
		if err != nil {
			return fmt.Errorf("insert build: %w", err)
		}
		payload, _ := json.Marshal(contracts.BuildPayload{BuildID: bid.String()})
		if _, err := q.InsertJob(ctx, db.InsertJobParams{Type: string(contracts.JobBuild), Payload: payload, ProjectID: projectRef, RequestedBy: approver}); err != nil {
			return fmt.Errorf("insert build job: %w", err)
		}
		if err := s.audit(ctx, q, req, "config.build", map[string]any{"app": it.App, "build_id": bid.String()}); err != nil {
			return err
		}
	}
	return nil
}

// applyRelease writes the release keys the file wrote (release, release_timeout,
// rollback) for one app. Keys the file did not write are left as they are.
func (s *Service) applyRelease(ctx context.Context, q *db.Queries, appID, projectID uuid.UUID, fa moduloyml.App) error {
	if !fa.Wrote(moduloyml.KeyRelease) && !fa.Wrote(moduloyml.KeyReleaseTimeout) && !fa.Wrote(moduloyml.KeyRollback) {
		return nil
	}
	p := db.ApplyConfigAppReleaseParams{ID: appID, ProjectID: projectID}
	if fa.Wrote(moduloyml.KeyRelease) {
		p.ReleaseCommand = pgtype.Text{String: fa.Release, Valid: true}
	}
	if fa.Wrote(moduloyml.KeyReleaseTimeout) {
		p.ReleaseTimeoutSeconds = pgtype.Int4{Int32: int32(fa.ReleaseTimeout), Valid: true}
	}
	if fa.Wrote(moduloyml.KeyRollback) {
		p.RollbackCommand = pgtype.Text{String: fa.Rollback, Valid: true}
	}
	n, err := q.ApplyConfigAppRelease(ctx, p)
	if err != nil {
		return writeFailure(err, "write release settings")
	}
	if n != 1 {
		return &refusal{reason: reasonChangedAgain}
	}
	return nil
}

// writeFailure turns a refusal from the database (a unique name, a CHECK, the
// databases limits trigger) into a refusal with fixed wording; anything else is
// an infrastructure fault and is returned as an error, so the job retries.
func writeFailure(err error, what string) error {
	var pe *pgconn.PgError
	if errors.As(err, &pe) {
		switch pe.Code {
		case "23505":
			return &refusal{reason: reasonNameTaken}
		case "23514":
			if strings.HasPrefix(pe.Message, "database ") && (strings.HasSuffix(pe.Message, "reached") || strings.HasSuffix(pe.Message, "exhausted")) {
				return &refusal{reason: "A database limit was reached (" + pe.Message + "), so nothing was applied."}
			}
			if strings.HasPrefix(pe.Message, "crate ") && (strings.HasSuffix(pe.Message, "reached") || strings.HasSuffix(pe.Message, "exhausted")) {
				return &refusal{reason: "A crate limit was reached (" + pe.Message + "), so nothing was applied."}
			}
			return &refusal{reason: reasonLimit}
		}
	}
	return fmt.Errorf("%s: %w", what, err)
}

// storedPlanHasFileItems reports whether a stored plan holds anything that came
// from a modulo.yml (a plan of a repo that was never connected holds only
// app_deploy items, notes and problems).
func storedPlanHasFileItems(raw []byte) bool {
	var items []contracts.PlanItem
	if json.Unmarshal(raw, &items) != nil {
		return false
	}
	for _, it := range items {
		switch it.Type {
		case contracts.PlanAppDeploy, contracts.PlanNote, contracts.PlanProblem:
		default:
			return true
		}
	}
	return false
}

// isDirect says the request was an admin's own push, decided when it was
// recorded. The sync records those with the pusher as decided_by and the
// default decision_input {}; the panel's approve always writes a "removals" key
// (even empty), so a member who was promoted and approved their own request is
// not direct: they saw a plan and made choices. Anything unreadable is not direct.
func isDirect(req db.ChangeRequest) bool {
	if !req.RequestedBy.Valid || !req.DecidedBy.Valid || req.RequestedBy.UUID != req.DecidedBy.UUID {
		return false
	}
	var m map[string]json.RawMessage
	if json.Unmarshal(req.DecisionInput, &m) != nil || m == nil {
		return false
	}
	_, has := m["removals"]
	return !has
}
