// Package authz is the agent's copy of the panel's permission table
// (panel/src/server/permissions.ts). The agent re-checks the requester's
// role before running a job. A test fails if this table
// drifts from the panel's MIN_ROLE.
package authz

// Roles, lowest to highest. The names match the CHECK on memberships.role.
var roles = []string{"viewer", "developer", "admin", "owner"}

// MinRole maps an action to the lowest role that may do it. Only actions the
// agent knows about are listed; every one must match the panel's MIN_ROLE.
var MinRole = map[string]string{
	"project.view":   "viewer",
	"logs.view":      "viewer",
	"metrics.view":   "viewer",
	"database.logs":  "developer",
	"deploy.trigger": "developer",
	"env.edit":       "developer",
	"database.add":   "developer",
	"app.manage":     "admin",

	// Approvals. Approving a request, and so any change that deploys
	// without one, needs this. Platform admins pass every check.
	"deploy.approve": "admin",

	// Backups.
	"backup.view":    "developer",
	"backup.manage":  "admin",
	"backup.restore": "admin",
	"database.dump":  "admin",
	"domain.manage":  "admin",

	"cloudflare.manage": "admin",

	// Managed databases. The project creator is the owner; platform
	// admins pass every check.
	"database.link":    "developer", // link, unlink, redeploy linked apps
	"database.restart": "developer",
	"database.rotate":  "admin", // rotating a database password needs admin
	"database.delete":  "owner",
	"database.read":    "developer", // schema, rows, count, read-mode console, Redis scan and get
	"database.write":   "admin",     // write-mode statements, Redis delete and expire

	// Desktop access: personal logins and access windows.
	"database.connect_read":  "developer",
	"database.connect_write": "admin",
	"database.access_manage": "owner",

	// Crates. The project creator is the owner; platform admins pass every check.
	"crate.view":          "viewer",
	"crate.browse":        "developer", // list, preview, download (not viewers)
	"crate.upload":        "developer", // upload, new folder
	"crate.delete_object": "developer", // delete files and folders
	"crate.add":           "developer",
	"crate.link":          "developer", // link, unlink, redeploy linked apps
	"crate.rotate":        "admin",     // replace the crate's keys
	"crate.quota":         "admin",
	"crate.delete":        "owner", // typed name
}

// Allowed mirrors the panel's allowed(): platform admins can do everything,
// no role means no access, an unknown role or action means no.
func Allowed(role string, isPlatformAdmin bool, action string) bool {
	if isPlatformAdmin {
		return true
	}
	min, ok := MinRole[action]
	if !ok {
		return false
	}
	return rank(role) >= 0 && rank(role) >= rank(min)
}

func rank(role string) int {
	for i, r := range roles {
		if r == role {
			return i
		}
	}
	return -1
}

// PlatformAdminJob reports whether a job of this type, when it carries a
// requester, needs that person to be a platform admin right now. A project role
// is never enough: these jobs belong to no project and no panel action maps to
// them, so they sit outside MinRole and the drift test. The same type queued
// without a requester is the agent's own schedule and is not checked.
func PlatformAdminJob(jobType string) bool {
	switch jobType {
	case "prune_build_cache", "system_backup_run", "system_backup_test", "database_rename", "backup_prefix_move", "cf_tunnel_rename":
		return true
	}
	return false
}

// JobAction is the action a user needs to have a job of this type run on
// their behalf. ok is false for types with no user-facing meaning.
func JobAction(jobType string) (action string, ok bool) {
	switch jobType {
	case "build", "deploy":
		// A person who is not a project admin only ever files a request;
		// an admin's approval queues the work in the admin's name. So a build or
		// deploy job that carries a requester needs deploy.approve, whatever the
		// route that inserted it (defence in depth). Jobs with no requester (the
		// verified webhook, reconcile) are not checked.
		return "deploy.approve", true
	case "delete_app":
		return "app.manage", true
	case "domain_add", "domain_verify", "domain_remove":
		return "domain.manage", true
	case "cf_connect", "cf_disconnect":
		return "cloudflare.manage", true
	case "database_create":
		return "database.add", true
	case "database_restart":
		return "database.restart", true
	case "database_rotate_password": // admins and above
		return "database.rotate", true
	case "database_delete":
		return "database.delete", true
	case "db_read", "migrations_read": // the reader queries the user's database
		return "database.read", true
	case "db_write":
		return "database.write", true
	// This is the floor for an APP target; a request for a database
	// needs more, and the job type cannot say which it is. The handlers MUST
	// call ObsAction with the target before doing any work.
	case "logs_query", "logs_tail":
		return "logs.view", true
	case "metrics_query":
		return "metrics.view", true
	// Desktop access. The handlers also require database.connect_write when the login
	// is a write login, and database.access_manage when the login or window is
	// not the requester's, reading the row (the type alone cannot say).
	case "db_access_login", "db_access_open", "db_access_close", "db_access_remove":
		return "database.connect_read", true
	// database_usage and db_access_reap are system jobs: no requester, no action.
	// backup_run is also queued by the schedule with no requester; that
	// case is not checked (the queue skips jobs with no requested_by). backup_prune
	// and backup_schedule are system jobs. A person who asks for "Back up now" or a
	// connection test needs backup.manage.
	case "backup_test", "backup_run":
		return "backup.manage", true
	case "backup_restore":
		return "backup.restore", true
	case "db_dump":
		return "database.dump", true
	case "noop":
		return "project.view", true
	// change_apply runs as the approver. config_sync is a system job (no
	// requester), so it has no action here: a requester on it is refused.
	case "change_apply":
		return "deploy.approve", true
	// Both run as the admin who clicked, or who approved a member's
	// request. A member's click files a change request instead of a job.
	case "release_rollback", "release_restore":
		return "deploy.approve", true
	// This is the floor for each type. crate_write covers uploads and
	// deletes; the handler MUST also require crate.delete_object for a delete op
	// (the type alone cannot say; today both are developer). crate_usage and
	// crate_reconcile are system jobs: no requester, no action here.
	case "crate_create":
		return "crate.add", true
	case "crate_delete":
		return "crate.delete", true
	case "crate_link", "crate_unlink":
		return "crate.link", true
	case "crate_rotate":
		return "crate.rotate", true
	case "crate_read":
		return "crate.browse", true
	case "crate_write":
		return "crate.upload", true
	}
	return "", false
}

// ObsAction is the action an observability request needs, from its job type AND
// its target: the queue only knows the type, so it checks the app floor
// (JobAction) and the handler checks this before it reads anything. A database's
// logs are developer-only (Postgres logs failing statements with their data and
// viewers may not see rows); its metrics are viewer, like an app's.
func ObsAction(jobType string, database bool) (action string, ok bool) {
	switch jobType {
	case "logs_query", "logs_tail":
		if database {
			return "database.logs", true
		}
		return "logs.view", true
	case "metrics_query":
		return "metrics.view", true
	}
	return "", false
}

// CrashLinesAction is what reading the last lines kept with a crash needs. The
// crash facts themselves (kind, exit code, time) need only metrics.view.
func CrashLinesAction(database bool) string {
	if database {
		return "database.logs"
	}
	return "logs.view"
}
