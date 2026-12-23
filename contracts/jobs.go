package contracts

// JobType names a kind of job. It is stored in jobs.type, and the payload
// in jobs.payload must be the matching struct below, as JSON.
type JobType string

const (
	// JobNoop does nothing. It exists so the queue can be tested end to end
	// without any real job type.
	JobNoop JobType = "noop"
	// JobGithubEvent processes one stored webhook delivery.
	JobGithubEvent JobType = "github_event"
	// JobBuild builds one commit of an app.
	JobBuild JobType = "build"
	// JobPruneBuildCache prunes the BuildKit cache and old images.
	JobPruneBuildCache JobType = "prune_build_cache"
	// JobDeploy runs one deployment: the image becomes a hardened container,
	// is health-checked, and takes over the app's route.
	JobDeploy JobType = "deploy"
	// JobDeleteApp removes an app's containers, route, images and rows.
	JobDeleteApp JobType = "delete_app"
	// JobPruneRegistry prunes old images and garbage-collects the registry.
	JobPruneRegistry JobType = "prune_registry"
	// JobReconcile makes Docker and the route files match the database.
	JobReconcile JobType = "reconcile"
	// JobDomainAdd registers a new custom domain.
	JobDomainAdd JobType = "domain_add"
	// JobDomainVerify polls a pending domain until it is active, failed or past its deadline.
	JobDomainVerify JobType = "domain_verify"
	// JobDomainRemove removes a custom domain from Cloudflare, the route file and the database.
	JobDomainRemove JobType = "domain_remove"
	// JobCfConnect connects a user's Cloudflare account (Mode 2).
	JobCfConnect JobType = "cf_connect"
	// JobCfDisconnect removes a connected Cloudflare account and everything Modulo made in it.
	JobCfDisconnect JobType = "cf_disconnect"
	// JobCfTunnelRename renames the tunnel Modulo made in a connected Cloudflare account
	// to the configured TUNNEL_PREFIX name. Platform admins only; traffic is not interrupted.
	JobCfTunnelRename JobType = "cf_tunnel_rename"

	// Managed databases.

	// JobDatabaseCreate pulls the image, starts the container, initialises the roles and marks the row ready.
	JobDatabaseCreate JobType = "database_create"
	// JobDatabaseRestart stops and starts the existing container.
	JobDatabaseRestart JobType = "database_restart"
	// JobDatabaseDelete stops and removes the container and volume, frees the network and deletes the row.
	JobDatabaseDelete JobType = "database_delete"
	// JobDatabaseRotate makes a new app password, reseals it and redeploys the linked apps.
	JobDatabaseRotate JobType = "database_rotate_password"
	// JobDatabaseRename (platform admins only) moves one database to the
	// names and role family this agent is configured with: it copies the volume,
	// starts a new container, renames the roles inside and switches the row.
	// A no-op when the database already has them.
	JobDatabaseRename JobType = "database_rename"
	// JobDatabaseUsage is a system job, periodic: sizes, health and quota flags. No requester.
	JobDatabaseUsage JobType = "database_usage"
	// JobDbRead is a database browser read request.
	JobDbRead JobType = "db_read"
	// JobDbWrite is a database browser write request.
	JobDbWrite JobType = "db_write"
	// JobMigrationsRead reads which migrations the app's database says it has
	// applied: fixed read-only SQL on known tool tables. Needs database.read.
	JobMigrationsRead JobType = "migrations_read"

	// Desktop access (separable from the rest of the database features).

	// JobDbAccessLogin creates or changes a user's desktop login (verifier from the browser).
	JobDbAccessLogin JobType = "db_access_login"
	// JobDbAccessOpen opens an access window.
	JobDbAccessOpen JobType = "db_access_open"
	// JobDbAccessClose closes a window.
	JobDbAccessClose JobType = "db_access_close"
	// JobDbAccessRemove removes a login.
	JobDbAccessRemove JobType = "db_access_remove"
	// JobDbAccessReap is a system job that requeues itself every 30 s.
	JobDbAccessReap JobType = "db_access_reap"
)

// JobStatus mirrors the CHECK constraint on jobs.status.
type JobStatus string

const (
	JobQueued    JobStatus = "queued"
	JobRunning   JobStatus = "running"
	JobSucceeded JobStatus = "succeeded"
	JobFailed    JobStatus = "failed"
	JobCancelled JobStatus = "cancelled"
)

// NoopPayload is the payload for JobNoop.
type NoopPayload struct {
	// Note is free text, echoed to the agent's log.
	Note string `json:"note"`
}

// GithubEventPayload is the payload for JobGithubEvent.
type GithubEventPayload struct {
	// DeliveryID is the X-GitHub-Delivery id, the key in github_deliveries.
	DeliveryID string `json:"delivery_id"`
}

// BuildPayload is the payload for JobBuild.
type BuildPayload struct {
	BuildID string `json:"build_id"`
}

// PruneBuildCachePayload is the payload for JobPruneBuildCache.
type PruneBuildCachePayload struct{}

// BuildStatus mirrors the CHECK constraint on builds.status.
type BuildStatus string

const (
	BuildQueued    BuildStatus = "queued"
	BuildRunning   BuildStatus = "running"
	BuildSucceeded BuildStatus = "succeeded"
	BuildFailed    BuildStatus = "failed"
	BuildCancelled BuildStatus = "cancelled"
	BuildTimedOut  BuildStatus = "timed_out"
)

// BuildMode mirrors the CHECK constraint on builds.mode.
type BuildMode string

const (
	BuildModeDockerfile BuildMode = "dockerfile"
	BuildModeRailpack   BuildMode = "railpack"
)

// DeployPayload is the payload for JobDeploy.
type DeployPayload struct {
	DeploymentID string `json:"deployment_id"`
}

// DeleteAppPayload is the payload for JobDeleteApp.
type DeleteAppPayload struct {
	AppID string `json:"app_id"`
}

// PruneRegistryPayload is the payload for JobPruneRegistry.
type PruneRegistryPayload struct{}

// ReconcilePayload is the payload for JobReconcile.
type ReconcilePayload struct{}

// DeploymentStatus mirrors the CHECK constraint on deployments.status.
type DeploymentStatus string

const (
	DeploymentQueued     DeploymentStatus = "queued"
	DeploymentDeploying  DeploymentStatus = "deploying"
	DeploymentLive       DeploymentStatus = "live"
	DeploymentSuperseded DeploymentStatus = "superseded"
	DeploymentFailed     DeploymentStatus = "failed"
	DeploymentCancelled  DeploymentStatus = "cancelled"
)

// DeployTrigger mirrors the CHECK constraint on deployments.trigger.
type DeployTrigger string

const (
	DeployTriggerPush     DeployTrigger = "push"
	DeployTriggerManual   DeployTrigger = "manual"
	DeployTriggerRedeploy DeployTrigger = "redeploy"
	DeployTriggerRollback DeployTrigger = "rollback"
)

// AppStatus mirrors the CHECK constraint on apps.status.
type AppStatus string

const (
	AppActive   AppStatus = "active"
	AppDeleting AppStatus = "deleting"
)

// Docker label keys on every container and network the agent creates. Routes
// never come from labels; the labels are for reconcile and
// cleanup only.
const (
	LabelProject    = "modulo.project"
	LabelApp        = "modulo.app"
	LabelDeployment = "modulo.deployment"
)

// DomainPayload is the payload for JobDomainAdd, JobDomainVerify and JobDomainRemove.
type DomainPayload struct {
	DomainID string `json:"domain_id"`
}

// CfAccountPayload is the payload for JobCfConnect and JobCfDisconnect.
type CfAccountPayload struct {
	CfAccountID string `json:"cf_account_id"`
}

// DomainMode mirrors the CHECK constraint on domains.mode.
type DomainMode string

const (
	// DomainModeSaas is Mode 1: Cloudflare for SaaS, any DNS provider.
	DomainModeSaas DomainMode = "saas"
	// DomainModeAccount is Mode 2: a connected Cloudflare account.
	DomainModeAccount DomainMode = "account"
)

// DomainStatus mirrors the CHECK constraint on domains.status.
type DomainStatus string

const (
	DomainPending  DomainStatus = "pending"
	DomainActive   DomainStatus = "active"
	DomainFailed   DomainStatus = "failed"
	DomainRemoving DomainStatus = "removing"
)

// CfAccountStatus mirrors the CHECK constraint on cf_accounts.status.
type CfAccountStatus string

const (
	CfConnecting    CfAccountStatus = "connecting"
	CfConnected     CfAccountStatus = "connected"
	CfError         CfAccountStatus = "error"
	CfDisconnecting CfAccountStatus = "disconnecting"
)

// SaasHostnameLimit is the Mode 1 cap. The database
// trigger enforces it; the panel and agent check it earlier for a readable error.
const SaasHostnameLimit = 50

// Docker label key on a Mode 2 connector container.
const LabelCfAccount = "modulo.cf_account"
