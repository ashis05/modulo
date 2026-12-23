//go:build integration

package changeapply

import "testing"

// release, release_timeout and rollback in a version 2 file.

const releaseYAML = `
version: 2
apps:
  web:
    port: 3000
    release: npx prisma migrate deploy
    release_timeout: 300
    rollback: npx knex migrate:down
  worker:
    memory: 512
`

func TestPushWritesReleaseKeysAndOwnership(t *testing.T) {
	f := newFix(t)
	f.connect()
	req, hash := f.pushRequest(pushOpts{yaml: releaseYAML, direct: true})
	if err := f.applyReq(req, hash); err != nil {
		t.Fatal(err)
	}
	if st, e := f.status(req); st != "applied" {
		t.Fatalf("status %q %q", st, e)
	}
	if f.appField("web", "release_command") != "npx prisma migrate deploy" ||
		f.appField("web", "release_timeout_seconds") != "300" ||
		f.appField("web", "rollback_command") != "npx knex migrate:down" {
		t.Fatal("release columns not written")
	}
	if got := f.appField("web", "managed_fields"); got != "{port,release,release_timeout,rollback}" {
		t.Fatalf("web managed %s", got)
	}
	// An app that wrote none of the keys keeps the defaults and does not own them.
	if f.appField("worker", "release_command") != "<null>" || f.appField("worker", "release_timeout_seconds") != "600" ||
		f.appField("worker", "rollback_command") != "<null>" || f.appField("worker", "managed_fields") != "{memory}" {
		t.Fatal("worker release settings")
	}
	if f.count(`SELECT 1 FROM audit_log WHERE action = 'config.app_create' AND metadata->>'fields' LIKE '%release_timeout%'`) != 1 {
		t.Fatal("audit does not name the release fields")
	}
}

func TestPushChangesAndFreesReleaseKeys(t *testing.T) {
	f := newFix(t)
	f.connect()
	req, hash := f.pushRequest(pushOpts{yaml: releaseYAML, direct: true})
	if err := f.applyReq(req, hash); err != nil {
		t.Fatal(err)
	}
	f.exec(`UPDATE builds SET status = 'succeeded'`)

	// A change of only the command is an app_update.
	changed := `
version: 2
apps:
  web:
    port: 3000
    release: node migrate.js
    release_timeout: 300
    rollback: npx knex migrate:down
  worker:
    memory: 512
`
	req, hash = f.pushRequest(pushOpts{commit: pushSha2, yaml: changed, direct: true})
	if err := f.applyReq(req, hash); err != nil {
		t.Fatal(err)
	}
	if f.appField("web", "release_command") != "node migrate.js" || f.appField("web", "rollback_command") != "npx knex migrate:down" {
		t.Fatal("changed command not written")
	}

	// Dropping the keys frees them; the values stay (the panel can edit them again).
	f.exec(`UPDATE builds SET status = 'succeeded'`)
	freed := `
version: 2
apps:
  web:
    port: 3000
  worker:
    memory: 512
`
	req, hash = f.pushRequest(pushOpts{commit: "cccccccccccccccccccccccccccccccccccccccc", yaml: freed, direct: true})
	if err := f.applyReq(req, hash); err != nil {
		t.Fatal(err)
	}
	if got := f.appField("web", "managed_fields"); got != "{port}" {
		t.Fatalf("managed after freeing: %s", got)
	}
	if f.appField("web", "release_command") != "node migrate.js" || f.appField("web", "release_timeout_seconds") != "300" {
		t.Fatal("freed values did not stay")
	}
}

// A member's push waits: nothing is written until an admin approves it.
func TestMemberPushLeavesReleaseUnchangedUntilApproved(t *testing.T) {
	f := newFix(t)
	f.connect()
	req, hash := f.pushRequest(pushOpts{yaml: releaseYAML}) // a member's push
	f.exec(`UPDATE change_requests SET status = 'pending', decided_by = NULL, decided_at = NULL WHERE id = $1`, req)
	if f.count(`SELECT 1 FROM apps`) != 0 {
		t.Fatal("a waiting request created an app")
	}
	// Apply while it is still pending: refused, nothing written.
	_ = f.applyReq(req, hash)
	if f.count(`SELECT 1 FROM apps WHERE release_command IS NOT NULL`) != 0 {
		t.Fatal("a waiting request wrote a release command")
	}
	// Approved: written.
	f.exec(`UPDATE change_requests SET status = 'applying', decided_by = $2, decided_at = now() WHERE id = $1`, req, f.admin)
	if err := f.applyReq(req, hash); err != nil {
		t.Fatal(err)
	}
	if st, e := f.status(req); st != "applied" {
		t.Fatalf("status %q %q", st, e)
	}
	if f.appField("web", "release_command") != "npx prisma migrate deploy" {
		t.Fatal("approved request did not write the command")
	}
}

// A file with no release keys never reads or writes the release columns of an app
// (a command set in the panel stays, and the file does not come to own it).
func TestPushWithoutReleaseKeysLeavesThePanelsCommandAlone(t *testing.T) {
	f := newFix(t)
	f.connect()
	first := "version: 2\napps:\n  web:\n    port: 3000\n"
	req, hash := f.pushRequest(pushOpts{yaml: first, direct: true})
	if err := f.applyReq(req, hash); err != nil {
		t.Fatal(err)
	}
	f.exec(`UPDATE builds SET status = 'succeeded'`)
	f.exec(`UPDATE apps SET release_command = 'npm run migrate', release_timeout_seconds = 90, rollback_command = 'npm run down' WHERE slug = 'web'`)
	second := "version: 2\napps:\n  web:\n    port: 3001\n"
	req, hash = f.pushRequest(pushOpts{commit: pushSha2, yaml: second, direct: true})
	if err := f.applyReq(req, hash); err != nil {
		t.Fatal(err)
	}
	if st, e := f.status(req); st != "applied" {
		t.Fatalf("status %q %q", st, e)
	}
	if f.appField("web", "port") != "3001" {
		t.Fatal("the file's own key was not applied")
	}
	if f.appField("web", "release_command") != "npm run migrate" || f.appField("web", "release_timeout_seconds") != "90" || f.appField("web", "rollback_command") != "npm run down" {
		t.Fatal("a file without release keys changed the release columns")
	}
	if got := f.appField("web", "managed_fields"); got != "{port}" {
		t.Fatalf("managed fields %s", got)
	}
}
