package cratemgr

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"sync"
	"time"

	"github.com/ashis05/modulo/agent/internal/authz"
	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/agent/internal/deps"
	"github.com/ashis05/modulo/agent/internal/garage"
	"github.com/ashis05/modulo/agent/internal/keylock"
	"github.com/ashis05/modulo/agent/internal/queue"
	"github.com/ashis05/modulo/agent/internal/routes"
	"github.com/ashis05/modulo/agent/internal/secrets"
	"github.com/ashis05/modulo/contracts"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Sealer is what the manager needs from *secrets.Service.
type Sealer interface {
	SealOwn(plain []byte) (sealed []byte, keyID string, err error)
	OpenSealed(sealed []byte, keyID string) (secrets.Secret, error)
}

// Store is the part of *db.Queries the manager uses.
type Store interface {
	GetBucket(ctx context.Context, id uuid.UUID) (db.Bucket, error)
	ListBucketsForReconcile(ctx context.Context) ([]db.Bucket, error)
	CountReadyBuckets(ctx context.Context) (int64, error)
	GetPlatformBaseDomain(ctx context.Context) (string, error)
	TransitionBucketStatus(ctx context.Context, arg db.TransitionBucketStatusParams) (int64, error)
	SetBucketError(ctx context.Context, arg db.SetBucketErrorParams) (int64, error)
	SealBucketBrowseKey(ctx context.Context, arg db.SealBucketBrowseKeyParams) (db.Bucket, error)
	SetBucketUsage(ctx context.Context, arg db.SetBucketUsageParams) (int64, error)
	DeleteBucketRow(ctx context.Context, id uuid.UUID) (int64, error)

	GetBucketLink(ctx context.Context, id uuid.UUID) (db.BucketLink, error)
	ListBucketLinksForBucket(ctx context.Context, bucketID uuid.UUID) ([]db.BucketLink, error)
	ListBucketLinksForReconcile(ctx context.Context) ([]db.BucketLink, error)
	SealBucketLinkKey(ctx context.Context, arg db.SealBucketLinkKeyParams) (db.BucketLink, error)
	RotateBucketLinkKey(ctx context.Context, arg db.RotateBucketLinkKeyParams) (db.BucketLink, error)
	TransitionBucketLinkStatus(ctx context.Context, arg db.TransitionBucketLinkStatusParams) (int64, error)
	DeleteBucketLinkRow(ctx context.Context, id uuid.UUID) (int64, error)
	ClearBucketLinkRetiring(ctx context.Context, arg db.ClearBucketLinkRetiringParams) (int64, error)
	ListRetiringBucketLinks(ctx context.Context) ([]db.ListRetiringBucketLinksRow, error)

	InsertAudit(ctx context.Context, arg db.InsertAuditParams) error
	IsPlatformAdmin(ctx context.Context, id uuid.UUID) (bool, error)
	GetUserAccessKinds(ctx context.Context, id uuid.UUID) ([]string, error)
	GetMembershipRole(ctx context.Context, arg db.GetMembershipRoleParams) (db.GetMembershipRoleRow, error)
}

var _ Store = (*db.Queries)(nil)

// Locker serialises work per crate across jobs.
type Locker interface {
	Lock(ctx context.Context, key string) (unlock func(), err error)
}

// RouteWriter owns s3.yml (routes.S3Writer).
type RouteWriter interface {
	Write(ctx context.Context, baseDomain string) error
	Remove(ctx context.Context) error
}

var _ RouteWriter = (*routes.S3Writer)(nil)

// Service runs the crate jobs.
type Service struct {
	Store  Store
	Garage garage.Admin // nil: crates are not configured
	S3     garage.S3Opener
	Sealer Sealer
	Locker Locker
	Routes RouteWriter
	// Redeployer queues the redeploy a rotation needs (nil: none).
	Redeployer Redeployer
	Log        *slog.Logger

	// KeyPrefix starts the name of every key this service makes and is what the
	// reconcile treats as its own. Empty means contracts.CrateKeyNamePrefix; tests that
	// share one Garage use their own so they never touch each other's keys.
	KeyPrefix string
	// CORSOrigins is the panel's origin (scheme://host). Empty skips the CORS rule.
	CORSOrigins []string
	// LayoutCapacityBytes is the single node's capacity in the layout.
	LayoutCapacityBytes int64
	// FreeFloorBytes: crate_create and a quota increase are refused when the data
	// volume has less free space than this (0 disables the check).
	FreeFloorBytes int64
	// FreeFloorBytes also gates uploads (CheckDisk). UploadAbortAge: unfinished multipart
	// uploads older than this are aborted (all of them for a crate at its quota, or
	// platform-wide when the disk is below the floor).
	UploadAbortAge time.Duration
	// RetireAfter: a rotated link's old key is deleted at the latest this long after
	// the rotation. RetireGrace: how long after a newer deployment is live the old
	// container (which still holds the old key) may keep running.
	RetireAfter time.Duration
	RetireGrace time.Duration
	Now         func() time.Time

	diskMu  sync.Mutex // guards the cached free-space answer of CheckDisk
	diskAt  time.Time
	diskLow bool
	passMu  sync.Mutex // one reconcile or usage pass at a time in this process
}

// New builds the production service. With crates not configured (no Garage URL or
// token) it still returns a Service: every crate job then fails with garage_unavailable.
func New(d deps.Deps) *Service {
	s := &Service{
		Store:               d.Q,
		Log:                 d.Log,
		Locker:              poolLocker{pool: d.Pool},
		Redeployer:          &poolRedeployer{pool: d.Pool},
		LayoutCapacityBytes: int64(contracts.CratePlatformBudgetMB) << 20,
		FreeFloorBytes:      int64(d.Config.CratesFreeFloorGB * (1 << 30)),
		UploadAbortAge:      contracts.CrateUploadAbortAgeHours * time.Hour,
		RetireAfter:         contracts.CrateRetireKeyAfterMinutes * time.Minute,
		RetireGrace:         2 * time.Minute,
	}
	if d.Secrets != nil {
		s.Sealer = d.Secrets
	}
	if u, err := url.Parse(d.Config.PanelBaseURL); err == nil && u.Scheme != "" && u.Host != "" {
		s.CORSOrigins = []string{u.Scheme + "://" + u.Host}
	}
	if d.Config.CratesConfigured() {
		if c, err := garage.NewClient(d.Config.GarageAdminURL, secrets.NewSecret(d.Config.GarageAdminToken.Value()), nil); err == nil {
			s.Garage = c
			s.S3 = garage.S3Dialer{Endpoint: d.Config.GarageS3URL}
		}
	}
	if w, err := routes.NewS3Writer(d.Config.TraefikRoutesDir); err == nil {
		s.Routes = w
	}
	return s
}

func (s *Service) log() *slog.Logger {
	if s.Log != nil {
		return s.Log
	}
	return slog.Default()
}

func (s *Service) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

// Configured reports whether Garage is reachable by configuration.
func (s *Service) Configured() bool { return s.Garage != nil && s.S3 != nil && s.Sealer != nil }

// poolLocker is the per-key lock of keylock, as in dbmgr.
type poolLocker struct{ pool *pgxpool.Pool }

func (l poolLocker) Lock(ctx context.Context, key string) (func(), error) {
	_, u, err := keylock.Lock(ctx, l.pool, key)
	return u, err
}

func (l poolLocker) LockCtx(ctx context.Context, key string) (context.Context, func(), error) {
	return keylock.Lock(ctx, l.pool, key)
}

func (l poolLocker) TryLockCtx(ctx context.Context, key string) (context.Context, func(), bool, error) {
	return keylock.TryLock(ctx, l.pool, key)
}

func lockKey(bucketID uuid.UUID) string { return "crate:" + bucketID.String() }

// Handlers returns the queue handler for one crate job type.
func (s *Service) Handlers(t contracts.JobType) queue.Handler {
	switch t {
	case contracts.JobCrateCreate:
		return s.HandleCreate
	case contracts.JobCrateDelete:
		return s.HandleDelete
	case contracts.JobCrateLink:
		return s.HandleLink
	case contracts.JobCrateUnlink:
		return s.HandleUnlink
	case contracts.JobCrateRotate:
		return s.HandleRotate
	case contracts.JobCrateUsage:
		return s.HandleUsage
	case contracts.JobCrateReconcile:
		return s.HandleReconcile
	}
	return func(context.Context, db.Job) error {
		return queue.Permanent(fmt.Errorf("cratemgr does not handle %s", t))
	}
}

// errNotConfigured is the permanent failure of a crate job on a server without Garage.
var errNotConfigured = queue.Permanent(errors.New(contracts.CrateErrGarageUnavailable + ": crates are not configured on this server"))

// codeError carries a fixed crate error code. Its text is the code, nothing else.
type codeError struct{ code string }

func (e *codeError) Error() string { return e.code }

// Code returns the fixed code carried by err (a *codeError or a garage error), or "".
func Code(err error) string {
	var ce *codeError
	if errors.As(err, &ce) {
		return ce.code
	}
	var ge *garage.Error
	if errors.As(err, &ge) {
		return ge.Code()
	}
	return ""
}

// stepError names the step that failed. Its text is what the user sees in
// buckets.error, so it never wraps the underlying error's text.
type stepError struct {
	step string
	err  error
}

func (e *stepError) Error() string { return e.step + ": " + e.err.Error() }
func (e *stepError) Unwrap() error { return e.err }

func step(name string, err error) error {
	if err == nil {
		return nil
	}
	return &stepError{step: name, err: err}
}

// failMessage is the fixed text stored in buckets.error: the step, and a code when
// there is one. Garage's text never goes in (it can echo ids).
func failMessage(verb string, err error) string {
	var se *stepError
	if errors.As(err, &se) {
		if c := Code(se.err); c == contracts.CrateErrLowDisk {
			return "The server is low on disk space, so the crate was not created. Free some space, then retry."
		}
		return fmt.Sprintf("%s failed at: %s. Retry, or delete the crate.", verb, se.step)
	}
	return verb + " failed. Retry, or delete the crate."
}

// parse reads a payload.
func parse(job db.Job, v any, typ string) error {
	if err := json.Unmarshal(job.Payload, v); err != nil {
		return queue.Permanent(fmt.Errorf("bad %s payload: %w", typ, err))
	}
	return nil
}

func parseID(s, what string) (uuid.UUID, error) {
	id, err := uuid.Parse(s)
	if err != nil {
		return uuid.Nil, queue.Permanent(fmt.Errorf("bad %s id in payload", what))
	}
	return id, nil
}

// lockCrate takes the per-crate lock. Its context ends if the lock is lost.
func (s *Service) lockCrate(ctx context.Context, bucketID uuid.UUID) (context.Context, func(), error) {
	lctx, unlock, err := keylock.Via(ctx, s.Locker, lockKey(bucketID))
	if err != nil {
		return ctx, nil, fmt.Errorf("lock crate: %w", err)
	}
	return lctx, unlock, nil
}

// loadCrate parses a CratePayload, takes the crate's lock and only then reads the
// row. A missing row returns unlock == nil and a nil error: nothing to do.
func (s *Service) loadCrate(ctx context.Context, job db.Job, typ string) (context.Context, db.Bucket, func(), error) {
	var row db.Bucket
	if !s.Configured() {
		return ctx, row, nil, errNotConfigured
	}
	var p contracts.CratePayload
	if err := parse(job, &p, typ); err != nil {
		return ctx, row, nil, err
	}
	id, err := parseID(p.CrateID, "crate")
	if err != nil {
		return ctx, row, nil, err
	}
	lctx, unlock, err := s.lockCrate(ctx, id)
	if err != nil {
		return ctx, row, nil, err
	}
	row, err = s.Store.GetBucket(lctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		s.log().Info(typ+": the crate is already gone", "crate_id", id)
		unlock()
		return ctx, row, nil, nil
	}
	if err != nil {
		unlock()
		return ctx, row, nil, fmt.Errorf("load crate: %w", err)
	}
	if job.ProjectID.Valid && job.ProjectID.UUID != row.ProjectID {
		unlock()
		return ctx, row, nil, queue.Permanent(fmt.Errorf("%s job and crate are in different projects", typ))
	}
	return lctx, row, unlock, nil
}

// loadLink parses a CrateLinkPayload, finds the link's crate, takes that crate's lock
// and re-reads the link under it. A missing link returns unlock == nil.
func (s *Service) loadLink(ctx context.Context, job db.Job, typ string) (context.Context, db.BucketLink, db.Bucket, func(), error) {
	var link db.BucketLink
	var row db.Bucket
	if !s.Configured() {
		return ctx, link, row, nil, errNotConfigured
	}
	var p contracts.CrateLinkPayload
	if err := parse(job, &p, typ); err != nil {
		return ctx, link, row, nil, err
	}
	id, err := parseID(p.LinkID, "link")
	if err != nil {
		return ctx, link, row, nil, err
	}
	link, err = s.Store.GetBucketLink(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		s.log().Info(typ+": the link is already gone", "link_id", id)
		return ctx, link, row, nil, nil
	}
	if err != nil {
		return ctx, link, row, nil, fmt.Errorf("load link: %w", err)
	}
	lctx, unlock, err := s.lockCrate(ctx, link.BucketID)
	if err != nil {
		return ctx, link, row, nil, err
	}
	link, err = s.Store.GetBucketLink(lctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		unlock()
		return ctx, link, row, nil, nil
	}
	if err != nil {
		unlock()
		return ctx, link, row, nil, fmt.Errorf("load link: %w", err)
	}
	row, err = s.Store.GetBucket(lctx, link.BucketID)
	if err != nil {
		unlock()
		return ctx, link, row, nil, fmt.Errorf("load crate: %w", err)
	}
	if job.ProjectID.Valid && job.ProjectID.UUID != row.ProjectID {
		unlock()
		return ctx, link, row, nil, queue.Permanent(fmt.Errorf("%s job and crate are in different projects", typ))
	}
	return lctx, link, row, unlock, nil
}

// authorize is the role re-check. The queue checks it too, but only when
// the job has a requester; a job without one is refused.
func (s *Service) authorize(ctx context.Context, job db.Job, projectID uuid.UUID, action string) error {
	if !job.RequestedBy.Valid {
		return queue.Permanent(fmt.Errorf("not_allowed: %s needs a requester", action))
	}
	access, err := authz.CheckSignIn(ctx, s.Store, job.RequestedBy.UUID)
	if err != nil {
		return err
	}
	if access != authz.AccessAllowed {
		return queue.Permanent(errors.New("forbidden: the requester is blocked or no longer on the allowlist"))
	}
	admin, err := s.Store.IsPlatformAdmin(ctx, job.RequestedBy.UUID)
	if errors.Is(err, pgx.ErrNoRows) {
		return queue.Permanent(errors.New("the requester no longer exists"))
	}
	if err != nil {
		return fmt.Errorf("check platform admin: %w", err)
	}
	role := ""
	m, err := s.Store.GetMembershipRole(ctx, db.GetMembershipRoleParams{ProjectID: projectID, UserID: job.RequestedBy.UUID})
	switch {
	case errors.Is(err, pgx.ErrNoRows):
	case err != nil:
		return fmt.Errorf("check membership: %w", err)
	default:
		role = m.Role
	}
	if !authz.Allowed(role, admin, action) {
		return queue.Permanent(fmt.Errorf("forbidden: the requester may not do %s here", action))
	}
	return nil
}

// audit writes one audit row. Metadata is names only: never a key, a secret or a URL.
func (s *Service) audit(ctx context.Context, job db.Job, row db.Bucket, action string, extra map[string]string) error {
	meta := map[string]string{"slug": row.Slug, "project_id": row.ProjectID.String()}
	for k, v := range extra {
		meta[k] = v
	}
	if !job.RequestedBy.Valid {
		meta["via"] = string(contracts.CrateViaModuloYml)
	}
	b, _ := json.Marshal(meta)
	return s.Store.InsertAudit(ctx, db.InsertAuditParams{
		ActorID: job.RequestedBy, ProjectID: uuid.NullUUID{UUID: row.ProjectID, Valid: true},
		Action: action, Target: pgtype.Text{String: row.Slug, Valid: true}, Metadata: b,
	})
}

func text(s string) pgtype.Text { return pgtype.Text{String: s, Valid: s != ""} }

func str(s ...string) []string { return s }

// transition moves a crate's status only from the expected ones. changed is false when
// somebody else (the panel marking it deleting) got there first.
func (s *Service) transition(ctx context.Context, id uuid.UUID, from []string, to contracts.CrateStatus, msg string) (bool, error) {
	n, err := s.Store.TransitionBucketStatus(ctx, db.TransitionBucketStatusParams{
		ID: id, FromStatuses: from, ToStatus: string(to), Error: text(msg),
	})
	if err != nil {
		return false, fmt.Errorf("set status %s: %w", to, err)
	}
	return n > 0, nil
}

// quotaBytes is a crate's quota in bytes.
func quotaBytes(row db.Bucket) int64 { return int64(row.QuotaMb) << 20 }

// maxObjects is what the agent sets as maxObjects: the row's value, else the cap.
func maxObjects(row db.Bucket) int64 {
	if row.MaxObjects.Valid {
		return int64(row.MaxObjects.Int32)
	}
	return contracts.CrateMaxObjects
}

// FitsQuota reports whether an object of size bytes may be added to a crate whose
// Garage-side numbers are bytes (stored) and unfinished (parts of uploads nobody
// completed). The quota is approximate (concurrent writers can overshoot), so this
// is a pre-check for the upload dialog and for upload_begin, not a guarantee.
func FitsQuota(quotaMB int32, bytes, unfinished, size int64) bool {
	return bytes+unfinished+size <= int64(quotaMB)<<20
}
