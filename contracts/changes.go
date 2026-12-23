package contracts

// Whole projects from a version 2 modulo.yml, and approvals.
// The strings below mirror CHECK constraints in
// db/migrations/00017_config_and_approvals.sql.

const (
	// JobConfigSync reads modulo.yml at a pushed commit of a connected repo and
	// records the result. It is a system job: it has no requester.
	JobConfigSync JobType = "config_sync"
	// JobChangeApply applies one approved change request. It runs as the approver
	// (the job's requester), whom the agent re-checks for deploy.approve.
	JobChangeApply JobType = "change_apply"
)

// ConfigSyncPayload is the payload for JobConfigSync.
type ConfigSyncPayload struct {
	ConfigSourceID string `json:"config_source_id"`
	// CommitSHA is the pushed commit (40 hex characters).
	CommitSHA string `json:"commit_sha"`
	// DeliveryID is the webhook delivery that caused this; the pusher is read from
	// it again. Empty when an admin has just connected the repo in the panel: the
	// person is then config_sources.connected_by.
	DeliveryID string `json:"delivery_id,omitempty"`
}

// ChangeApplyPayload is the payload for JobChangeApply. No plan travels in the
// job: the agent reads the request and recomputes the plan.
type ChangeApplyPayload struct {
	RequestID string `json:"request_id"`
	// PlanHash is the hash the approver was shown. The agent refuses if the
	// recomputed plan hashes differently.
	PlanHash string `json:"plan_hash"`
}

// ChangeRequestKind mirrors the CHECK on change_requests.kind.
type ChangeRequestKind string

const (
	ChangePush     ChangeRequestKind = "push"
	ChangeBuild    ChangeRequestKind = "build"
	ChangeRedeploy ChangeRequestKind = "redeploy"
	ChangeRollback ChangeRequestKind = "rollback"
	// A member's "Undo last migration" and "Restore database". An admin
	// does these directly; a member's click files one of these for an admin to approve.
	ChangeReleaseRollback ChangeRequestKind = "release_rollback"
	ChangeReleaseRestore  ChangeRequestKind = "release_restore"
)

// ChangeRequestStatus mirrors the CHECK on change_requests.status.
type ChangeRequestStatus string

const (
	ChangePending    ChangeRequestStatus = "pending"
	ChangeApplying   ChangeRequestStatus = "applying"
	ChangeApplied    ChangeRequestStatus = "applied"
	ChangeRejected   ChangeRequestStatus = "rejected"
	ChangeSuperseded ChangeRequestStatus = "superseded"
	ChangeFailed     ChangeRequestStatus = "failed"
)

// ConfigSourceStatus mirrors the CHECK on config_sources.status.
type ConfigSourceStatus string

const (
	ConfigWaiting ConfigSourceStatus = "waiting"
	ConfigOK      ConfigSourceStatus = "ok"
	ConfigInvalid ConfigSourceStatus = "invalid"
	ConfigMissing ConfigSourceStatus = "missing"
)

// PlanItemType is one kind of entry in a change request's plan.
type PlanItemType string

const (
	PlanAppCreate      PlanItemType = "app_create"
	PlanAppAdopt       PlanItemType = "app_adopt"
	PlanAppUpdate      PlanItemType = "app_update"
	PlanFieldRelease   PlanItemType = "field_release"
	PlanAppRemove      PlanItemType = "app_remove"
	PlanDatabaseCreate PlanItemType = "database_create"
	PlanDatabaseLink   PlanItemType = "database_link"
	PlanLinkRelease    PlanItemType = "link_release"
	// Crates declared in modulo.yml. The panel reads these by name (crate-plan.ts).
	// crate_create makes a crate (quota in QuotaMB), crate_link links an app to a crate
	// (Message names the variable prefix) and crate_link_release says an app's list no
	// longer names a crate: the link stays, only the file stops speaking for it.
	PlanCrateCreate      PlanItemType = "crate_create"
	PlanCrateLink        PlanItemType = "crate_link"
	PlanCrateLinkRelease PlanItemType = "crate_link_release"
	// PlanAppDeploy is one app that will be built at the pushed commit.
	PlanAppDeploy PlanItemType = "app_deploy"
	// PlanProblem blocks approval: nothing is applied while a plan has one.
	PlanProblem PlanItemType = "problem"
	// PlanNote is information only (for example a database version that differs).
	PlanNote PlanItemType = "note"
)

// Managed field names: the keys of an app in modulo.yml, and the values allowed
// in apps.managed_fields. Only a key the file wrote is file-owned.
const (
	FieldRoot          = "root"
	FieldPort          = "port"
	FieldHealth        = "health"
	FieldHealthTimeout = "health_timeout"
	FieldMemory        = "memory"
	FieldCPU           = "cpu"
	FieldReadOnly      = "read_only"
	FieldDatabases     = "databases"
	// Releases and rollbacks.
	FieldRelease        = "release"
	FieldReleaseTimeout = "release_timeout"
	FieldRollback       = "rollback"
	// The list of crates an app is linked to from the file.
	FieldCrates = "crates"
)

// ManagedFields lists every managed field name, in a fixed order.
var ManagedFields = []string{
	FieldRoot, FieldPort, FieldHealth, FieldHealthTimeout,
	FieldMemory, FieldCPU, FieldReadOnly, FieldDatabases,
	FieldRelease, FieldReleaseTimeout, FieldRollback,
	FieldCrates,
}

// PlanFieldChange is one field of an app_update. Values are shown as text: names
// and numbers only, never a secret.
type PlanFieldChange struct {
	Field string `json:"field"`
	From  string `json:"from"`
	To    string `json:"to"`
}

// PlanItem is one entry of change_requests.plan. Plans hold names and numbers only.
type PlanItem struct {
	Type PlanItemType `json:"type"`
	// App and Database are slugs; empty when the item is about the other kind.
	App      string `json:"app,omitempty"`
	Database string `json:"database,omitempty"`
	// Crate is a crate name (crate_create, crate_link, crate_link_release); QuotaMB is
	// the size of a crate_create. Names and numbers only, never a key.
	Crate   string `json:"crate,omitempty"`
	QuotaMB int    `json:"quotaMb,omitempty"`
	// Fields lists what an app_create, app_adopt or app_update writes or what a
	// field_release frees.
	Fields []PlanFieldChange `json:"fields,omitempty"`
	// Message is the text of a problem or a note.
	Message string `json:"message,omitempty"`
}

// Caps for a version 2 modulo.yml and for plans (also the parser's limits; a test keeps them equal).
const (
	ConfigMaxBytes     = 16 * 1024
	ConfigMaxApps      = 8
	ConfigMaxDatabases = 4
	ConfigMaxCrates    = 5
	ConfigMaxDepth     = 5
	ConfigMaxNodes     = 256
	// MaxPlanItems is also a CHECK on change_requests.plan.
	MaxPlanItems = 256
)
