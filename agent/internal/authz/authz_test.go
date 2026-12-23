package authz

import (
	"os"
	"path/filepath"
	"regexp"
	"testing"
)

func TestAllowed(t *testing.T) {
	tests := []struct {
		name   string
		role   string
		admin  bool
		action string
		want   bool
	}{
		{"owner builds", "owner", false, "deploy.trigger", true},
		{"developer builds", "developer", false, "deploy.trigger", true},
		{"viewer cannot build", "viewer", false, "deploy.trigger", false},
		{"no role cannot build", "", false, "deploy.trigger", false},
		{"platform admin without a role", "", true, "deploy.trigger", true},
		{"developer cannot manage apps", "developer", false, "app.manage", false},
		{"unknown role", "root", false, "project.view", false},
		{"unknown action", "owner", false, "nuke", false},
		{"viewer can view", "viewer", false, "project.view", true},
		{"developer cannot manage domains", "developer", false, "domain.manage", false},
		{"admin manages domains", "admin", false, "domain.manage", true},
		{"developer cannot manage cloudflare", "developer", false, "cloudflare.manage", false},
		{"admin manages cloudflare", "admin", false, "cloudflare.manage", true},
		{"developer reads a database", "developer", false, "database.read", true},
		{"viewer cannot read a database", "viewer", false, "database.read", false},
		{"developer cannot write a database", "developer", false, "database.write", false},
		{"admin writes a database", "admin", false, "database.write", true},
		{"admin cannot delete a database", "admin", false, "database.delete", false},
		{"owner deletes a database", "owner", false, "database.delete", true},
		{"platform admin deletes a database", "", true, "database.delete", true},
		{"developer connects read", "developer", false, "database.connect_read", true},
		{"developer cannot connect write", "developer", false, "database.connect_write", false},
		{"admin cannot manage access", "admin", false, "database.access_manage", false},
		{"viewer reads app logs", "viewer", false, "logs.view", true},
		{"viewer reads metrics", "viewer", false, "metrics.view", true},
		{"viewer cannot read database logs", "viewer", false, "database.logs", false},
		{"developer reads database logs", "developer", false, "database.logs", true},
		{"non-member reads no logs", "", false, "logs.view", false},
		{"viewer sees a crate", "viewer", false, "crate.view", true},
		{"viewer cannot browse a crate", "viewer", false, "crate.browse", false},
		{"developer browses a crate", "developer", false, "crate.browse", true},
		{"developer uploads", "developer", false, "crate.upload", true},
		{"developer deletes objects", "developer", false, "crate.delete_object", true},
		{"viewer cannot upload", "viewer", false, "crate.upload", false},
		{"developer adds a crate", "developer", false, "crate.add", true},
		{"developer links a crate", "developer", false, "crate.link", true},
		{"developer cannot rotate a crate key", "developer", false, "crate.rotate", false},
		{"admin rotates a crate key", "admin", false, "crate.rotate", true},
		{"developer cannot change a quota", "developer", false, "crate.quota", false},
		{"admin changes a quota", "admin", false, "crate.quota", true},
		{"admin cannot delete a crate", "admin", false, "crate.delete", false},
		{"owner deletes a crate", "owner", false, "crate.delete", true},
		{"platform admin deletes a crate", "", true, "crate.delete", true},
		{"non-member browses nothing", "", false, "crate.view", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := Allowed(tt.role, tt.admin, tt.action); got != tt.want {
				t.Fatalf("Allowed = %v", got)
			}
		})
	}
}

func TestJobAction(t *testing.T) {
	if a, ok := JobAction("build"); !ok || a != "deploy.approve" {
		t.Fatalf("build -> %q %v", a, ok)
	}
	for typ, want := range map[string]string{"deploy": "deploy.approve", "delete_app": "app.manage",
		"domain_add": "domain.manage", "domain_verify": "domain.manage", "domain_remove": "domain.manage",
		"cf_connect": "cloudflare.manage", "cf_disconnect": "cloudflare.manage"} {
		if a, ok := JobAction(typ); !ok || a != want {
			t.Fatalf("%s -> %q %v", typ, a, ok)
		}
	}
	for typ, want := range map[string]string{
		"database_create": "database.add", "database_restart": "database.restart",
		"database_rotate_password": "database.rotate", "database_delete": "database.delete",
		"db_read": "database.read", "migrations_read": "database.read", "db_write": "database.write",
		"db_access_login": "database.connect_read", "db_access_open": "database.connect_read",
		"db_access_close": "database.connect_read", "db_access_remove": "database.connect_read"} {
		if a, ok := JobAction(typ); !ok || a != want {
			t.Fatalf("%s -> %q %v", typ, a, ok)
		}
	}
	for typ, want := range map[string]string{
		"crate_create": "crate.add", "crate_delete": "crate.delete", "crate_link": "crate.link",
		"crate_unlink": "crate.link", "crate_rotate": "crate.rotate", "crate_read": "crate.browse",
		"crate_write": "crate.upload"} {
		if a, ok := JobAction(typ); !ok || a != want {
			t.Fatalf("%s -> %q %v", typ, a, ok)
		}
		if _, known := MinRole[want]; !known {
			t.Fatalf("%s maps to %q, which is not in MinRole", typ, want)
		}
	}
	for _, typ := range []string{"crate_usage", "crate_reconcile"} {
		if _, ok := JobAction(typ); ok {
			t.Fatalf("%s is a system job: no requester, no action", typ)
		}
	}
	for typ, want := range map[string]string{"logs_query": "logs.view", "logs_tail": "logs.view", "metrics_query": "metrics.view"} {
		if a, ok := JobAction(typ); !ok || a != want {
			t.Fatalf("%s -> %q %v", typ, a, ok)
		}
	}
	for _, typ := range []string{"prune_registry", "reconcile", "database_usage", "db_access_reap"} {
		if _, ok := JobAction(typ); ok {
			t.Fatalf("%s has no requester and no action", typ)
		}
	}
	if _, ok := JobAction("mystery"); ok {
		t.Fatal("unknown job types have no action")
	}
}

// The agent's table must equal the panel's MIN_ROLE for every action the
// agent knows. The test reads permissions.ts directly, so a change on one
// side only fails CI.
func TestMinRoleMatchesPanel(t *testing.T) {
	dir, _ := os.Getwd()
	var src []byte
	for d := dir; ; d = filepath.Dir(d) {
		b, err := os.ReadFile(filepath.Join(d, "panel", "src", "server", "permissions.ts"))
		if err == nil {
			src = b
			break
		}
		if filepath.Dir(d) == d {
			t.Fatal("panel/src/server/permissions.ts not found")
		}
	}
	block := regexp.MustCompile(`(?s)export const MIN_ROLE = \{(.*?)\} as const`).FindSubmatch(src)
	if block == nil {
		t.Fatal("MIN_ROLE block not found in permissions.ts")
	}
	panel := map[string]string{}
	for _, m := range regexp.MustCompile(`"([a-z._]+)":\s*"([a-z]+)"`).FindAllSubmatch(block[1], -1) {
		panel[string(m[1])] = string(m[2])
	}
	if len(panel) == 0 {
		t.Fatal("parsed no actions from MIN_ROLE")
	}
	for action, role := range MinRole {
		if panel[action] != role {
			t.Errorf("action %q: agent says %q, panel says %q", action, role, panel[action])
		}
	}
}

func TestPlatformAdminJob(t *testing.T) {
	if !PlatformAdminJob("prune_build_cache") {
		t.Error("a requested prune needs a platform admin")
	}
	for _, typ := range []string{"build", "deploy", "noop", "prune_registry", "mystery", ""} {
		if PlatformAdminJob(typ) {
			t.Errorf("%q must keep its own rule", typ)
		}
	}
	// No project action maps to the prune: a role can never stand in for it.
	if _, ok := JobAction("prune_build_cache"); ok {
		t.Error("prune_build_cache must not map to a project action")
	}
}

func TestObsAction(t *testing.T) {
	for _, c := range []struct {
		job      string
		database bool
		want     string
	}{
		{"logs_query", false, "logs.view"},
		{"logs_tail", false, "logs.view"},
		{"metrics_query", false, "metrics.view"},
		{"logs_query", true, "database.logs"},
		{"logs_tail", true, "database.logs"},
		{"metrics_query", true, "metrics.view"},
	} {
		if got, ok := ObsAction(c.job, c.database); !ok || got != c.want {
			t.Errorf("ObsAction(%s, database=%v) = %q %v, want %q", c.job, c.database, got, ok, c.want)
		}
		// The queue's floor never asks for more than the target-aware check does.
		floor, _ := JobAction(c.job)
		if rank(MinRole[floor]) > rank(MinRole[c.want]) {
			t.Errorf("%s: the queue floor %q is stricter than %q", c.job, floor, c.want)
		}
	}
	if _, ok := ObsAction("build", false); ok {
		t.Error("a build is not an observability request")
	}
	if CrashLinesAction(false) != "logs.view" || CrashLinesAction(true) != "database.logs" {
		t.Error("crash lines follow the logs action of the target")
	}
	// A viewer sees a database's metrics, not its logs or crash lines.
	if !Allowed("viewer", false, mustObs(t, "metrics_query", true)) {
		t.Error("viewer should read database metrics")
	}
	if Allowed("viewer", false, mustObs(t, "logs_query", true)) || Allowed("viewer", false, CrashLinesAction(true)) {
		t.Error("viewer must not read database logs or crash lines")
	}
}

func mustObs(t *testing.T, job string, db bool) string {
	t.Helper()
	a, ok := ObsAction(job, db)
	if !ok {
		t.Fatalf("no action for %s", job)
	}
	return a
}

// Backups: who may do what, and which job needs which action.
func TestBackupActions(t *testing.T) {
	for _, c := range []struct {
		role, action string
		want         bool
	}{
		{"viewer", "backup.view", false},
		{"developer", "backup.view", true},
		{"developer", "backup.manage", false},
		{"admin", "backup.manage", true},
		{"developer", "backup.restore", false},
		{"admin", "backup.restore", true},
		{"developer", "database.dump", false},
		{"admin", "database.dump", true},
		{"", "backup.view", false},
	} {
		if got := Allowed(c.role, false, c.action); got != c.want {
			t.Errorf("Allowed(%q, %q) = %v, want %v", c.role, c.action, got, c.want)
		}
	}
	if !Allowed("", true, "backup.restore") {
		t.Error("a platform admin passes every project check")
	}
	for typ, want := range map[string]string{
		"backup_test": "backup.manage", "backup_run": "backup.manage",
		"backup_restore": "backup.restore", "db_dump": "database.dump",
	} {
		if a, ok := JobAction(typ); !ok || a != want {
			t.Errorf("JobAction(%q) = %q, %v; want %q", typ, a, ok, want)
		}
	}
	// System jobs have no user action: a requester on one is refused.
	for _, typ := range []string{"backup_schedule", "backup_prune", "system_backup_run", "system_backup_test"} {
		if _, ok := JobAction(typ); ok {
			t.Errorf("%q must not map to a project action", typ)
		}
	}
	for _, typ := range []string{"system_backup_run", "system_backup_test", "database_rename", "backup_prefix_move", "cf_tunnel_rename"} {
		if !PlatformAdminJob(typ) {
			t.Errorf("%q needs a platform admin", typ)
		}
	}
}

// Every action the panel's table has for backups must exist in the agent's table
// too (the other direction of the drift test above).
func TestPanelBackupActionsKnownToAgent(t *testing.T) {
	for _, a := range []string{"backup.view", "backup.manage", "backup.restore", "database.dump"} {
		if _, ok := MinRole[a]; !ok {
			t.Errorf("agent table lacks %q", a)
		}
	}
}

// Approvals: approving needs admin; change_apply runs as the approver; config_sync
// is a system job with no requester and no action.
func TestApproveActions(t *testing.T) {
	for _, c := range []struct {
		role string
		want bool
	}{{"viewer", false}, {"developer", false}, {"admin", true}, {"owner", true}, {"", false}} {
		if got := Allowed(c.role, false, "deploy.approve"); got != c.want {
			t.Errorf("Allowed(%q, deploy.approve) = %v, want %v", c.role, got, c.want)
		}
	}
	if !Allowed("", true, "deploy.approve") {
		t.Error("a platform admin passes every project check")
	}
	if a, ok := JobAction("change_apply"); !ok || a != "deploy.approve" {
		t.Errorf("JobAction(change_apply) = %q, %v", a, ok)
	}
	if a, ok := JobAction("config_sync"); ok {
		t.Errorf("config_sync is a system job, got action %q", a)
	}
	if PlatformAdminJob("change_apply") || PlatformAdminJob("config_sync") {
		t.Error("neither is a platform-admin job")
	}
	// Undo and restore need an admin too.
	for _, typ := range []string{"release_rollback", "release_restore"} {
		if a, ok := JobAction(typ); !ok || a != "deploy.approve" {
			t.Errorf("JobAction(%s) = %q, %v", typ, a, ok)
		}
		if PlatformAdminJob(typ) {
			t.Errorf("%s is not a platform-admin job", typ)
		}
	}
	// A build or deploy job that carries a requester needs deploy.approve.
	for _, typ := range []string{"build", "deploy"} {
		if a, _ := JobAction(typ); a != "deploy.approve" {
			t.Errorf("%s needs %q, want deploy.approve", typ, a)
		}
	}
}
