package contracts

// Crates, project storage on Garage. In the database a crate is a
// "bucket" (SDKs expect S3 terms); "crate" is the name people see and the
// modulo.yml key. The strings and numbers below
// mirror CHECK constraints and triggers in db/migrations/00024_crates.sql; a
// test (crates_test.go) fails on drift.

// CrateStatus mirrors the CHECK on buckets.status.
type CrateStatus string

const (
	CrateCreating CrateStatus = "creating"
	CrateReady    CrateStatus = "ready"
	CrateError    CrateStatus = "error"
	CrateDeleting CrateStatus = "deleting"
)

// CrateLinkStatus mirrors the CHECK on bucket_links.status.
type CrateLinkStatus string

const (
	CrateLinkPending  CrateLinkStatus = "pending"
	CrateLinkReady    CrateLinkStatus = "ready"
	CrateLinkRevoking CrateLinkStatus = "revoking"
	CrateLinkFailed   CrateLinkStatus = "failed"
)

// CrateCreatedVia mirrors the CHECK on buckets.created_via.
type CrateCreatedVia string

const (
	CrateViaPanel     CrateCreatedVia = "panel"
	CrateViaModuloYml CrateCreatedVia = "modulo_yml"
)

// Limits. Also written in migration 00024 (the limits triggers and the column
// CHECKs); a test fails on drift.
const (
	MaxCratesPerProject     = 5
	MaxCratesPlatform       = 12
	MaxCrateLinksPerProject = 20
	CrateQuotaMinMB         = 100
	CrateQuotaMaxMB         = 10240
	CrateQuotaDefaultMB     = 5120
	// CratePlatformBudgetMB is the sum of every crate's quota: 25 GB. The agent also
	// uses it as the Garage layout capacity.
	CratePlatformBudgetMB = 25600
	// CrateMaxObjects is the maxObjects the agent sets on every crate.
	CrateMaxObjects = 1000000
	// CrateFreeFloorGBDefault: the agent refuses crate_create and a quota increase when
	// the data volume has less free space than this (CRATES_FREE_FLOOR_GB overrides).
	CrateFreeFloorGBDefault = 15
	// A modulo.yml may create at most this many crates per build and per day
	// (the same cap databases have).
	MaxYmlCratesPerBuild = 2
	MaxYmlCratesPerDay   = 4
)

// Browser and presign limits.
const (
	CratePresignTTLSeconds = 300
	// CratePartSize is the multipart part size the web app slices files into.
	CratePartSize = 16 << 20
	// CrateMaxPartSize is the largest part a presigned URL may be asked for (Cloudflare
	// caps a request body at 100 MB).
	CrateMaxPartSize = 64 << 20
	CrateMaxParts    = 10000
	// CrateSingleUploadMax is the largest object that uses one presigned PUT.
	CrateSingleUploadMax = 16 << 20
	// CratePartURLBatch is how many part URLs one request returns.
	CratePartURLBatch = 20
	CratePageSize     = 200
	CrateDeleteBatch  = 1000
	// CrateDeleteCap is the most objects one delete request removes.
	CrateDeleteCap = 100000
	// CrateMaxKeyBytes is the longest object key the agent accepts.
	CrateMaxKeyBytes = 1024
	// CrateResultMaxBytes caps a sealed answer (the same cap as the database browser).
	CrateResultMaxBytes = 2 << 20
	// CrateUploadAbortAgeHours: the usage pass aborts unfinished multipart uploads older
	// than this (and every unfinished upload of a crate at its quota, whatever its age).
	CrateUploadAbortAgeHours = 2
	// CrateRetireKeyAfterMinutes: a rotated link's old key is deleted when the redeploy
	// is live or after this long, whichever is first.
	CrateRetireKeyAfterMinutes = 60
)

// Slug and env prefix rules. The SQL CHECKs use the same patterns.
const (
	// CrateSlugPattern is the crate slug (same shape as a database slug). A slug may not
	// start with "modulo-".
	CrateSlugPattern = `^[a-z]([a-z0-9-]{0,28}[a-z0-9])?$`
	// CrateEnvPrefixPattern is a link's env prefix; the default prefix also matches it.
	CrateEnvPrefixPattern = `^[A-Z][A-Z0-9_]{0,24}_$`
	CrateDefaultEnvPrefix = "S3_"
	// CrateKeyNamePrefix starts the name of every key the agent makes in Garage, so the
	// reconcile can tell Modulo's keys from anything else.
	CrateKeyNamePrefix = "modulo-"
	// CrateRegion is the S3 region of every crate.
	CrateRegion = "garage"
	// CrateHostLabel is the label of the S3 hostname under the base domain (s3.<base>). It is
	// a reserved app slug.
	CrateHostLabel = "s3"
)

// The six variables a link gives an app are <prefix> + one of these.
const (
	CrateEnvEndpoint       = "ENDPOINT"
	CrateEnvRegion         = "REGION"
	CrateEnvBucket         = "BUCKET"
	CrateEnvAccessKeyID    = "ACCESS_KEY_ID"
	CrateEnvSecretKey      = "SECRET_ACCESS_KEY"
	CrateEnvForcePathStyle = "FORCE_PATH_STYLE"
)

// CrateEnvSuffixes lists the six suffixes, in a fixed order.
var CrateEnvSuffixes = []string{
	CrateEnvEndpoint, CrateEnvRegion, CrateEnvBucket,
	CrateEnvAccessKeyID, CrateEnvSecretKey, CrateEnvForcePathStyle,
}

// CrateEnvNames returns the six variable names a link with this prefix creates.
func CrateEnvNames(prefix string) []string {
	out := make([]string, len(CrateEnvSuffixes))
	for i, s := range CrateEnvSuffixes {
		out[i] = prefix + s
	}
	return out
}

// Garage key formats. Garage's own validation is loose, so the agent enforces these
// itself: "GK" and 24 hex digits for the id, 64 hex digits for the secret.
const (
	CrateGarageKeyIDPattern  = `^GK[0-9a-f]{24}$`
	CrateGarageSecretPattern = `^[0-9a-f]{64}$`
)

// Job types. The payload of each is below.
const (
	// JobCrateCreate makes the Garage bucket, its quota, the browse key and the CORS rule.
	JobCrateCreate JobType = "crate_create"
	// JobCrateDelete revokes the keys, empties and deletes the bucket and the row.
	JobCrateDelete JobType = "crate_delete"
	// JobCrateLink makes and seals a link's key.
	JobCrateLink JobType = "crate_link"
	// JobCrateUnlink deletes a link's key and the row.
	JobCrateUnlink JobType = "crate_unlink"
	// JobCrateRotate makes a new key for a link and retires the old one.
	JobCrateRotate JobType = "crate_rotate"
	// JobCrateUsage is a system job, periodic: sizes and the over-quota flag. No requester.
	JobCrateUsage JobType = "crate_usage"
	// JobCrateReconcile is a system job: layout, orphan keys, missing buckets, s3.yml. No requester.
	JobCrateReconcile JobType = "crate_reconcile"
	// JobCrateRead is a file browser read request (list, head, search, download, preview).
	JobCrateRead JobType = "crate_read"
	// JobCrateWrite is a file browser write request (mkdir, delete, uploads).
	JobCrateWrite JobType = "crate_write"
)

// CrateJobTypes lists every crate job type.
var CrateJobTypes = []JobType{
	JobCrateCreate, JobCrateDelete, JobCrateLink, JobCrateUnlink, JobCrateRotate,
	JobCrateUsage, JobCrateReconcile, JobCrateRead, JobCrateWrite,
}

// CratePayload is the payload for crate_create and crate_delete. No key, no name
// from the user: the agent reads the row.
type CratePayload struct {
	CrateID string `json:"crate_id"`
}

// CrateLinkPayload is the payload for crate_link, crate_unlink and crate_rotate.
type CrateLinkPayload struct {
	LinkID string `json:"link_id"`
}

// CrateUsagePayload is the payload for crate_usage.
type CrateUsagePayload struct{}

// CrateReconcilePayload is the payload for crate_reconcile.
type CrateReconcilePayload struct{}

// CrateRequestPayload is the only job payload for crate_read and crate_write.
type CrateRequestPayload struct {
	RequestID string `json:"request_id"`
}

// CrateOp is the kind of file browser request. It mirrors the CHECK on crate_requests.op.
type CrateOp string

const (
	CrateOpList           CrateOp = "list"
	CrateOpHead           CrateOp = "head"
	CrateOpSearch         CrateOp = "search"
	CrateOpMkdir          CrateOp = "mkdir"
	CrateOpDelete         CrateOp = "delete"
	CrateOpDownload       CrateOp = "download"
	CrateOpPreview        CrateOp = "preview"
	CrateOpUpload         CrateOp = "upload"
	CrateOpUploadPart     CrateOp = "upload_part"
	CrateOpUploadBegin    CrateOp = "upload_begin"
	CrateOpUploadComplete CrateOp = "upload_complete"
	CrateOpUploadAbort    CrateOp = "upload_abort"
)

// CrateOps lists every op.
var CrateOps = []CrateOp{
	CrateOpList, CrateOpHead, CrateOpSearch, CrateOpMkdir, CrateOpDelete, CrateOpDownload, CrateOpPreview,
	CrateOpUpload, CrateOpUploadPart, CrateOpUploadBegin, CrateOpUploadComplete, CrateOpUploadAbort,
}

// IsWrite reports whether the op changes data (mode "write", job crate_write).
// Presigning an upload is a write: it is the right to put bytes.
func (o CrateOp) IsWrite() bool {
	switch o {
	case CrateOpMkdir, CrateOpDelete, CrateOpUpload, CrateOpUploadPart,
		CrateOpUploadBegin, CrateOpUploadComplete, CrateOpUploadAbort:
		return true
	}
	return false
}

// CrateRequestStatus mirrors the CHECK on crate_requests.status.
type CrateRequestStatus string

const (
	CrateRequestQueued    CrateRequestStatus = "queued"
	CrateRequestRunning   CrateRequestStatus = "running"
	CrateRequestDone      CrateRequestStatus = "done"
	CrateRequestFailed    CrateRequestStatus = "failed"
	CrateRequestCancelled CrateRequestStatus = "cancelled"
	CrateRequestRefused   CrateRequestStatus = "refused"
)

// Fixed error codes for crate_requests.error_code and the failure of a crate job
// (never a message, never Garage's response text; the column CHECK is ^[a-z_]{3,24}$).
const (
	// CrateErrGarageUnavailable: Garage is down or crates are not configured (GARAGE_ADMIN_URL empty).
	CrateErrGarageUnavailable = "garage_unavailable"
	// CrateErrQuotaExceeded: the write would pass the crate's quota (also for a refused upload_begin).
	CrateErrQuotaExceeded = "quota_exceeded"
	// CrateErrNotReady: the crate or the link is not ready.
	CrateErrNotReady = "not_ready"
	// CrateErrTooLarge: the answer, the part, the object or the delete is over a cap.
	CrateErrTooLarge = "too_large"
	// CrateErrBadKey: an object key over 1024 bytes, with a control character or a leading "/".
	CrateErrBadKey      = "bad_key"
	CrateErrBadRequest  = "bad_request"
	CrateErrForbidden   = "forbidden"
	CrateErrRefused     = "refused"
	CrateErrTimeout     = "timeout"
	CrateErrBusy        = "busy"
	CrateErrInterrupted = "interrupted"
	CrateErrNotFound    = "not_found"
	// CrateErrNeedsConfirm: deleting a folder with more than one object needs the typed count.
	CrateErrNeedsConfirm = "needs_confirm"
	// CrateErrLowDisk: the host is below the free-space floor.
	CrateErrLowDisk = "low_disk"
	// CrateErrNoPreview: the content type is not on the preview allowlist (use download).
	CrateErrNoPreview = "no_preview"
)

// CratePreviewTypes is the allowlist for the preview op. Anything else (html, svg,
// xml included) is only ever served as an attachment, so uploaded markup never runs
// on the S3 origin.
var CratePreviewTypes = []string{
	"image/png", "image/jpeg", "image/gif", "image/webp", "image/avif",
	"text/plain", "application/json", "application/pdf",
}

// CrateRequestInput is sealed to the agent's public key by the panel. Nothing in it
// is ever stored in plaintext.
type CrateRequestInput struct {
	Op        CrateOp `json:"op"`
	ResultKey string  `json:"result_key"` // base64 X25519 public key; the agent seals the answer to it
	// Prefix is the folder being listed or searched, "" for the root. Keys are opaque
	// to Garage; the agent rejects any over 1024 bytes, with a control character or a
	// leading "/".
	Prefix   string   `json:"prefix,omitempty"`
	Query    string   `json:"query,omitempty"`  // search: a key prefix, no full text
	Cursor   string   `json:"cursor,omitempty"` // continuation token from the last page
	PageSize int      `json:"page_size,omitempty"`
	Key      string   `json:"key,omitempty"`  // head, download, preview, upload, mkdir (the folder name)
	Keys     []string `json:"keys,omitempty"` // delete: one or more keys
	// DeletePrefix makes delete remove every object under Prefix. The agent counts
	// first; more than one object needs Confirm to equal that count.
	DeletePrefix bool                 `json:"delete_prefix,omitempty"`
	Confirm      int                  `json:"confirm,omitempty"`
	ContentType  string               `json:"content_type,omitempty"` // upload and upload_begin
	Size         int64                `json:"size,omitempty"`         // upload and upload_begin: the object's bytes (quota pre-check)
	UploadID     string               `json:"upload_id,omitempty"`    // upload_part, upload_complete, upload_abort
	Parts        []int                `json:"parts,omitempty"`        // upload_part: part numbers, at most 20
	Done         []CrateCompletedPart `json:"done,omitempty"`         // upload_complete
}

// CrateCompletedPart is one finished part of a multipart upload.
type CrateCompletedPart struct {
	Number int    `json:"number"`
	ETag   string `json:"etag"`
}

// CrateEntry is one object in a listing.
type CrateEntry struct {
	Key          string `json:"key"`
	Size         int64  `json:"size"`
	LastModified string `json:"last_modified"` // RFC 3339
	ContentType  string `json:"content_type,omitempty"`
}

// CratePartURL is a presigned URL for one part of a multipart upload.
type CratePartURL struct {
	Number int    `json:"number"`
	URL    string `json:"url"`
}

// CrateResultBody is sealed by the agent to CrateRequestInput.ResultKey and opened by
// the panel, once. Presigned URLs travel only in here: never stored, never logged.
type CrateResultBody struct {
	// list and search: folders (common prefixes, each ending in "/") and objects.
	Folders []string     `json:"folders,omitempty"`
	Entries []CrateEntry `json:"entries,omitempty"`
	// NextCursor is set when there is another page.
	NextCursor string `json:"next_cursor,omitempty"`
	// head: one object.
	Head *CrateEntry `json:"head,omitempty"`
	// download, preview and upload: a presigned URL valid for CratePresignTTLSeconds.
	URL string `json:"url,omitempty"`
	// ExpiresAt is when URL (or every URLs entry) stops working. RFC 3339.
	ExpiresAt string `json:"expires_at,omitempty"`
	// upload_begin: the upload id; upload_part: the part URLs.
	UploadID string         `json:"upload_id,omitempty"`
	URLs     []CratePartURL `json:"urls,omitempty"`
	// delete: how many objects were counted (needs_confirm) or removed.
	Count int `json:"count,omitempty"`
	// Bytes is the total size of what was removed or uploaded, for the audit row.
	Bytes int64 `json:"bytes,omitempty"`
	// ErrorCode is one of the CrateErr constants; empty on success.
	ErrorCode string `json:"error_code,omitempty"`
}
