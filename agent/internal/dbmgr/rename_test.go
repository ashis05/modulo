package dbmgr

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/ashis05/modulo/agent/internal/dockerx"
	"github.com/ashis05/modulo/agent/internal/queue"
	"github.com/ashis05/modulo/contracts"
)

const copyOK = "SAME 12 files, tree meta+sha256 identical\n"

// renameExec answers the admin and role scripts of a rename like a database
// would, and records nothing itself (the fake does).
func renameExec(c dockerx.FakeExec) (int, string, error) {
	switch {
	case strings.Contains(c.Stdin, "pset tuples_only"):
		return 0, "3\n0\n", nil
	case len(c.Cmd) > 0 && c.Cmd[0] == "redis-cli" && strings.TrimSpace(c.Stdin) == "DBSIZE":
		return 0, "41\n", nil
	}
	return fakeExecReplies(c)
}

// movedFixture is a created database, ready for a platform admin to rename.
func movedFixture(t *testing.T, kind, version string) *fixture {
	t.Helper()
	f := newFixture(t, kind, version)
	f.st.row.RolePrefix = "acme" // a database in another family than the configured one
	f.dk.ExecFunc = renameExec
	if err := f.svc.HandleCreate(context.Background(), f.job(contracts.JobDatabaseCreate)); err != nil {
		t.Fatal(err)
	}
	f.requireStatus("ready")
	f.svc.NamePrefix, f.svc.RolePrefix = "modulo", "modulo"
	f.dk.OneOffLogs = copyOK
	f.dk.OneOffFunc = func(spec dockerx.ContainerSpec) (int, string, error) {
		if strings.HasPrefix(spec.Name, "modulo-vcheck-") {
			return 0, "USED_KB 1000\nAVAIL_KB 99999999\n", nil // 1 MB of data, ~95 GB free
		}
		return f.dk.OneOffExit, f.dk.OneOffLogs, nil
	}
	f.st.admin, f.st.hasRole = true, false // a platform admin with no project role
	return f
}

func (f *fixture) newNames() (container, volume string) {
	short := strings.ReplaceAll(f.row.ID.String(), "-", "")[24:]
	return "modulo-db-" + short, "modulo-dbdata-" + short
}

func TestRenameMovesAPostgresDatabase(t *testing.T) {
	f := movedFixture(t, "postgres", "18")
	oldName, oldVol := f.row.ContainerName.String, f.row.VolumeName.String
	newName, newVol := f.newNames()
	f.dk.Calls = nil
	f.dk.ExecCalls = nil

	if err := f.svc.HandleRename(context.Background(), f.job(contracts.JobDatabaseRename)); err != nil {
		t.Fatal(err)
	}
	f.requireStatus("ready")
	row := f.st.snapshot()
	if row.ContainerName.String != newName || row.VolumeName.String != newVol || row.RolePrefix != "modulo" {
		t.Fatalf("row = %q %q %q", row.ContainerName.String, row.VolumeName.String, row.RolePrefix)
	}
	// The new container: new name, new volume, new role in its env and health check, both aliases.
	c, ok := f.dk.Containers[newName]
	if !ok || !c.Running {
		t.Fatalf("new container missing: %v", f.dk.RunningNames())
	}
	env := strings.Join(c.Spec.Env, " ")
	if !strings.Contains(env, "POSTGRES_USER=modulo_admin") || strings.Contains(env, "acme_") {
		t.Fatalf("env %s", env)
	}
	if !strings.Contains(strings.Join(c.Spec.Healthcheck.Test, " "), "-U modulo_admin") {
		t.Fatalf("health check %v", c.Spec.Healthcheck.Test)
	}
	if c.Spec.Mounts[0].Source != newVol {
		t.Fatalf("mount %v", c.Spec.Mounts)
	}
	wantAliases := map[string]bool{"main-db": true, newName: true, oldName: true}
	for _, a := range c.Spec.Aliases {
		delete(wantAliases, a)
	}
	if len(wantAliases) != 0 {
		t.Fatalf("aliases %v", c.Spec.Aliases)
	}
	// The old container is gone and its volume was never touched.
	if _, ok := f.dk.Containers[oldName]; ok {
		t.Fatal("old container kept")
	}
	if _, ok := f.dk.Volumes[oldVol]; !ok {
		t.Fatal("the old volume is gone")
	}
	if len(f.dk.VolumesRemovedByRemove) != 0 {
		t.Fatalf("a volume was removed with its container: %v", f.dk.VolumesRemovedByRemove)
	}
	for _, v := range f.dk.CallsTo("RemoveVolume") {
		if strings.Contains(v, oldVol) {
			t.Fatalf("RemoveVolume touched the old volume: %v", f.dk.CallsTo("RemoveVolume"))
		}
	}
	// The copy helper: root with only the copy capabilities, no network, both volumes.
	var helper *dockerx.ContainerSpec
	for i := range f.dk.Specs {
		if strings.HasPrefix(f.dk.Specs[i].Name, "modulo-vcopy-") {
			helper = &f.dk.Specs[i]
		}
	}
	if helper == nil || helper.Network != "none" || !helper.ReadOnly || helper.CapDrop[0] != "ALL" || len(helper.CapAdd) != 4 ||
		len(helper.Mounts) != 2 || helper.Mounts[0].Source != oldVol || !helper.Mounts[0].ReadOnly || helper.Mounts[1].Source != newVol {
		t.Fatalf("helper %+v", helper)
	}
	// The roles were renamed through a temporary superuser, never as themselves.
	var renamed bool
	for _, e := range f.dk.ExecCalls {
		if strings.Contains(e.Stdin, "RENAME TO modulo_admin") {
			renamed = true
			if !strings.Contains(strings.Join(e.Cmd, " "), "-U rn_tmp_") {
				t.Fatalf("roles renamed as %v", e.Cmd)
			}
			for _, w := range []string{"acme_ro", "modulo_ro", "acme_rw", "modulo_rw"} {
				if !strings.Contains(e.Stdin, w) {
					t.Fatalf("script lacks %s", w)
				}
			}
		}
	}
	if !renamed {
		t.Fatal("the roles were not renamed")
	}
	// A password never sits in argv or the new container's env.
	f.assertNoSecretInArgvOrEnv()
	// The audit entry and health.
	if got := f.st.audits[len(f.st.audits)-1].Action; got != "database.renamed" {
		t.Fatalf("audit %q", got)
	}
	// Running it again is a no-op.
	f.dk.Calls = nil
	if err := f.svc.HandleRename(context.Background(), f.job(contracts.JobDatabaseRename)); err != nil {
		t.Fatal(err)
	}
	for _, m := range []string{"Stop", "CreateAndStart", "RunOneOff", "Remove", "RemoveKeepVolumes", "RemoveVolume"} {
		if f.count(m) != 0 {
			t.Fatalf("a second run called %s", m)
		}
	}
}

func TestRenameMovesARedisDatabase(t *testing.T) {
	f := movedFixture(t, "redis", "8")
	newName, newVol := f.newNames()
	f.dk.ExecCalls = nil
	if err := f.svc.HandleRename(context.Background(), f.job(contracts.JobDatabaseRename)); err != nil {
		t.Fatal(err)
	}
	f.requireStatus("ready")
	row := f.st.snapshot()
	if row.ContainerName.String != newName || row.VolumeName.String != newVol || row.RolePrefix != "modulo" {
		t.Fatalf("row = %+v", row)
	}
	c := f.dk.Containers[newName]
	if c == nil {
		t.Fatal("no new container")
	}
	acl := strings.Join(c.Spec.Env, " ")
	for _, u := range []string{"user modulo_admin ", "user modulo_ro ", "user modulo_rw ", "user modulo_health ", "user app "} {
		if !strings.Contains(acl, u) {
			t.Fatalf("ACL lacks %q", u)
		}
	}
	if strings.Contains(acl, "acme_") {
		t.Fatal("the new ACL still names acme_ users")
	}
	if !strings.Contains(strings.Join(c.Spec.Healthcheck.Test, " "), "--user modulo_health") {
		t.Fatalf("health check %v", c.Spec.Healthcheck.Test)
	}
	// Both key counts were compared (before on the old container, after on the new).
	var sizes int
	for _, e := range f.dk.ExecCalls {
		if strings.TrimSpace(e.Stdin) == "DBSIZE" {
			sizes++
		}
	}
	if sizes != 2 {
		t.Fatalf("DBSIZE ran %d times, want 2", sizes)
	}
	f.assertNoSecretInArgvOrEnv()
}

func TestRenameWithTheCurrentFamiliesDoesNothing(t *testing.T) {
	f := movedFixture(t, "postgres", "18")
	f.svc.NamePrefix, f.svc.RolePrefix = "acme", "acme" // the configured families equal the database's own
	f.dk.Calls = nil
	before := f.st.snapshot()
	if err := f.svc.HandleRename(context.Background(), f.job(contracts.JobDatabaseRename)); err != nil {
		t.Fatal(err)
	}
	if len(f.dk.Calls) != 0 {
		t.Fatalf("docker was called: %v", f.dk.Calls)
	}
	if f.st.snapshot().ContainerName != before.ContainerName || f.st.snapshot().Status != "ready" {
		t.Fatal("the row changed")
	}
}

func TestRenameIsForPlatformAdminsOnly(t *testing.T) {
	f := movedFixture(t, "postgres", "18")
	f.st.admin, f.st.hasRole, f.st.role = false, true, "owner" // a project owner is not enough
	f.dk.Calls = nil
	err := f.svc.HandleRename(context.Background(), f.job(contracts.JobDatabaseRename))
	if err == nil || !queue.IsPermanent(err) {
		t.Fatalf("owner rename: %v", err)
	}
	if len(f.dk.Calls) != 0 {
		t.Fatalf("docker was called: %v", f.dk.Calls)
	}
	f.requireStatus("ready")
	// No requester at all is refused too.
	f.st.admin = true
	if err := f.svc.HandleRename(context.Background(), f.systemJob(contracts.JobDatabaseRename)); err == nil || !queue.IsPermanent(err) {
		t.Fatalf("rename without a requester: %v", err)
	}
	if len(f.dk.Calls) != 0 {
		t.Fatal("docker was called without a requester")
	}
}

func TestRenameFailureLeavesTheOldDatabaseRunning(t *testing.T) {
	for _, at := range []string{"copy", "start", "roles"} {
		f := movedFixture(t, "postgres", "18")
		oldName, oldVol := f.row.ContainerName.String, f.row.VolumeName.String
		newName, newVol := f.newNames()
		switch at {
		case "copy":
			f.dk.OneOffExit, f.dk.OneOffLogs = 1, "DIFFER\n"
		case "start":
			f.dk.Fail = map[string]error{"CreateAndStart": errors.New("boom")}
		case "roles":
			f.dk.ExecFunc = func(c dockerx.FakeExec) (int, string, error) {
				if strings.Contains(c.Stdin, "RENAME TO") {
					return 1, "ERROR:  42501\n", nil
				}
				return renameExec(c)
			}
		}
		before := f.st.snapshot()
		f.dk.Calls = nil
		err := f.svc.HandleRename(context.Background(), f.job(contracts.JobDatabaseRename))
		if err == nil || !queue.IsPermanent(err) {
			t.Fatalf("%s: err = %v", at, err)
		}
		f.requireStatus("ready")
		row := f.st.snapshot()
		if row.ContainerName != before.ContainerName || row.VolumeName != before.VolumeName || row.RolePrefix != before.RolePrefix {
			t.Fatalf("%s: the row changed", at)
		}
		if !strings.Contains(row.Error.String, "The database is unchanged.") {
			t.Fatalf("%s: message %q", at, row.Error.String)
		}
		// The new container and volume are gone, the old ones are there and running again.
		if _, ok := f.dk.Containers[newName]; ok {
			t.Fatalf("%s: new container kept", at)
		}
		if _, ok := f.dk.Volumes[newVol]; ok {
			t.Fatalf("%s: new volume kept", at)
		}
		if c, ok := f.dk.Containers[oldName]; !ok || !c.Running {
			t.Fatalf("%s: old container not running", at)
		}
		if _, ok := f.dk.Volumes[oldVol]; !ok {
			t.Fatalf("%s: old volume lost", at)
		}
		for _, v := range f.dk.CallsTo("RemoveVolume") {
			if strings.Contains(v, oldVol) {
				t.Fatalf("%s: RemoveVolume touched the old volume", at)
			}
		}
	}
}

func TestRenameResumesAfterACrash(t *testing.T) {
	f := movedFixture(t, "postgres", "18")
	f.st.row.Status = "renaming" // an earlier run died after stopping the old container
	_, newVol := f.newNames()
	f.dk.Volumes[newVol] = dockerx.FakeVolume{Labels: map[string]string{contracts.LabelDatabase: f.row.ID.String()}}
	if err := f.svc.HandleRename(context.Background(), f.job(contracts.JobDatabaseRename)); err != nil {
		t.Fatal(err)
	}
	f.requireStatus("ready")
	if f.st.snapshot().RolePrefix != "modulo" {
		t.Fatal("not renamed")
	}
}

func TestRenameNeedsBothFamiliesTogether(t *testing.T) {
	f := movedFixture(t, "postgres", "18")
	f.svc.RolePrefix = "acme" // roles stay as they are, names would change
	err := f.svc.HandleRename(context.Background(), f.job(contracts.JobDatabaseRename))
	if err == nil || !queue.IsPermanent(err) {
		t.Fatalf("err = %v", err)
	}
}

func TestRenameRefusesABusyStatus(t *testing.T) {
	f := movedFixture(t, "postgres", "18")
	for _, st := range []string{"creating", "restarting", "deleting"} {
		f.st.row.Status = st
		if err := f.svc.HandleRename(context.Background(), f.job(contracts.JobDatabaseRename)); err == nil || !queue.IsPermanent(err) {
			t.Fatalf("%s: %v", st, err)
		}
		f.requireStatus(st)
	}
}

// Not enough room for a second copy: refuse before the database is stopped.
func TestRenameRefusesWhenTheDiskIsTooFull(t *testing.T) {
	f := movedFixture(t, "postgres", "18")
	oldName := f.row.ContainerName.String
	_, newVol := f.newNames()
	f.dk.OneOffFunc = func(spec dockerx.ContainerSpec) (int, string, error) {
		if strings.HasPrefix(spec.Name, "modulo-vcheck-") {
			return 0, "USED_KB 4194304\nAVAIL_KB 4194304\n", nil // 4 GiB of data, 4 GiB free
		}
		return 0, copyOK, nil
	}
	f.dk.Calls = nil
	err := f.svc.HandleRename(context.Background(), f.job(contracts.JobDatabaseRename))
	if err == nil || !queue.IsPermanent(err) {
		t.Fatalf("err = %v", err)
	}
	f.requireStatus("ready")
	msg := f.st.snapshot().Error.String
	if !strings.Contains(msg, "not enough free disk space") || !strings.Contains(msg, "The database is unchanged.") {
		t.Fatalf("message %q", msg)
	}
	if f.count("Stop") != 0 {
		t.Fatal("the database was stopped before the space check")
	}
	if c := f.dk.Containers[oldName]; c == nil || !c.Running {
		t.Fatal("the old container is not running")
	}
	if _, ok := f.dk.Volumes[newVol]; ok {
		t.Fatal("the empty new volume was kept")
	}
}

func TestCopyNeededKeepsAMargin(t *testing.T) {
	if got := copyNeeded(10 << 30); got != 10<<30+2<<30+512<<20 {
		t.Fatalf("need %d", got)
	}
	if copyNeeded(0) != 512<<20 {
		t.Fatal("an empty volume still needs the margin")
	}
}

// A helper left by a killed run is removed first.
func TestRenameRemovesAStaleCopyHelper(t *testing.T) {
	f := movedFixture(t, "postgres", "18")
	copyName, checkName := helperNames(f.row.ID.String())
	for _, n := range []string{copyName, checkName} {
		f.dk.Containers[n] = &dockerx.FakeContainer{ID: "stale-" + n, Networks: map[string]bool{}}
	}
	if err := f.svc.HandleRename(context.Background(), f.job(contracts.JobDatabaseRename)); err != nil {
		t.Fatal(err)
	}
	f.requireStatus("ready")
	removed := strings.Join(f.dk.CallsTo("RemoveKeepVolumes"), " ")
	for _, n := range []string{copyName, checkName} {
		if !strings.Contains(removed, n) {
			t.Fatalf("%s was not removed first: %s", n, removed)
		}
		if _, ok := f.dk.Containers[n]; ok {
			t.Fatalf("%s is still there", n)
		}
	}
}

// The original volume carries the database's label too; only the guard on the
// row's own volume keeps removeRenameVolume off it.
func TestRemoveRenameVolumeRefusesTheOriginal(t *testing.T) {
	f := movedFixture(t, "postgres", "18")
	oldVol := f.row.VolumeName.String
	f.dk.Calls = nil
	if err := f.svc.removeRenameVolume(context.Background(), f.st.snapshot(), oldVol); err == nil {
		t.Fatal("the original volume was removable")
	}
	if err := f.svc.removeRenameVolume(context.Background(), f.st.snapshot(), ""); err == nil {
		t.Fatal("an empty name was accepted")
	}
	if _, ok := f.dk.Volumes[oldVol]; !ok || f.count("RemoveVolume") != 0 {
		t.Fatal("the original volume was touched")
	}
	_, newVol := f.newNames()
	f.dk.Volumes[newVol] = dockerx.FakeVolume{Labels: map[string]string{contracts.LabelDatabase: f.row.ID.String()}}
	if err := f.svc.removeRenameVolume(context.Background(), f.st.snapshot(), newVol); err != nil {
		t.Fatal(err)
	}
	if _, ok := f.dk.Volumes[newVol]; ok {
		t.Fatal("the new volume stayed")
	}
}

// A delete that finds the leftovers of a rename removes them too.
func TestDeleteWhileRenamingRemovesTheNewContainerAndVolume(t *testing.T) {
	f := movedFixture(t, "postgres", "18")
	newName, newVol := f.newNames()
	lbl := map[string]string{contracts.LabelDatabase: f.row.ID.String()}
	f.dk.Containers[newName] = &dockerx.FakeContainer{ID: "n", Running: true, Networks: map[string]bool{}, Spec: dockerx.ContainerSpec{Name: newName, Labels: lbl}}
	f.dk.Volumes[newVol] = dockerx.FakeVolume{Labels: lbl}
	f.st.row.Status = "deleting"
	f.st.admin, f.st.hasRole = true, false
	if err := f.svc.HandleDelete(context.Background(), f.job(contracts.JobDatabaseDelete)); err != nil {
		t.Fatal(err)
	}
	if _, ok := f.dk.Containers[newName]; ok {
		t.Fatal("the new container is left")
	}
	if _, ok := f.dk.Volumes[newVol]; ok {
		t.Fatal("the new volume is left")
	}
	if len(f.dk.Volumes) != 0 || !f.st.deleted {
		t.Fatalf("volumes %v deleted %v", f.dk.Volumes, f.st.deleted)
	}
}

func TestCopyScriptIgnoresDirectorySizes(t *testing.T) {
	// Directories are compared by type, mode and owner only.
	if !strings.Contains(copyScript, `find . -type d -exec stat -c "%n %F %a %u:%g" {} +`) {
		t.Fatal("directory metadata must not include the size")
	}
	if !strings.Contains(copyScript, `find . ! -type d -exec stat -c "%n %F %a %u:%g %s" {} +`) {
		t.Fatal("non-directories must keep the size")
	}
	if !strings.Contains(copyScript, "sha256sum") || !strings.Contains(copyScript, "head -20") {
		t.Fatal("sha256 check or the diff output is missing")
	}
}

func TestCopyScriptRunsOnATreeWithAGrownDirectory(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("no sh")
	}
	root := t.TempDir()
	from, to := filepath.Join(root, "from"), filepath.Join(root, "to")
	sub := filepath.Join(from, "d")
	if err := os.MkdirAll(sub, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(to, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sub, "keep"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Grow the source directory, then shrink the entries again: the directory
	// keeps its size on most filesystems, the fresh copy does not get it.
	for i := 0; i < 600; i++ {
		_ = os.WriteFile(filepath.Join(sub, strings.Repeat("n", 100)+strconv.Itoa(i)), nil, 0o600)
	}
	ents, _ := os.ReadDir(sub)
	for _, e := range ents {
		if e.Name() != "keep" {
			_ = os.Remove(filepath.Join(sub, e.Name()))
		}
	}
	script := strings.NewReplacer("/from", from, "/to", to, "/tmp/", root+"/").Replace(copyScript)
	out, err := exec.Command("sh", "-c", script).CombinedOutput()
	if err != nil || !copyDoneRe.Match(out) {
		t.Fatalf("copy check failed: %v\n%s", err, out)
	}
	// A real difference still fails and prints the diff.
	if err := os.WriteFile(filepath.Join(to, "d", "keep"), []byte("y"), 0o600); err != nil {
		t.Fatal(err)
	}
	script = strings.NewReplacer("cp -a "+from+"/. "+to+"/", "true").Replace(script)
	out, err = exec.Command("sh", "-c", script).CombinedOutput()
	if err == nil || !strings.Contains(string(out), "DIFFER") || !strings.Contains(string(out), "keep") {
		t.Fatalf("want DIFFER with a diff, got %v\n%s", err, out)
	}
}

func TestRenameCopyFailureCarriesTheHelperOutput(t *testing.T) {
	f := movedFixture(t, "postgres", "18")
	f.dk.OneOffExit, f.dk.OneOffLogs = 1, "DIFFER\n< ./a 1\n> ./a 2\n"
	err := f.svc.HandleRename(context.Background(), f.job(contracts.JobDatabaseRename))
	if err == nil || !strings.Contains(err.Error(), "DIFFER") || !strings.Contains(err.Error(), "> ./a 2") {
		t.Fatalf("err = %v", err)
	}
}

func TestCheckRenamedRoles(t *testing.T) {
	for _, tc := range []struct {
		out string
		ok  bool
	}{
		{"3\n0\n", true},
		{" 3\n 0\n\n", true},
		{"3 0", true},
		{"3\n3\n", false},
		{"2\n1\n", false},
		{"0\n3\n", false},
		{"3\n", false},
		{"", false},
	} {
		err := checkRenamedRoles(tc.out)
		if (err == nil) != tc.ok {
			t.Errorf("checkRenamedRoles(%q) = %v, want ok=%v", tc.out, err, tc.ok)
		}
	}
}
