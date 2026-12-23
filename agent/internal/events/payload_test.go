package events

import "testing"

func TestPushBranch(t *testing.T) {
	const sha = "1111111111111111111111111111111111111111"
	zero := "0000000000000000000000000000000000000000"
	tests := []struct {
		name   string
		e      PushEvent
		branch string
		ok     bool
	}{
		{"branch push", PushEvent{Ref: "refs/heads/main", After: sha}, "main", true},
		{"slashed branch", PushEvent{Ref: "refs/heads/release/1.0", After: sha}, "release/1.0", true},
		{"tag", PushEvent{Ref: "refs/tags/v1", After: sha}, "", false},
		{"deleted flag", PushEvent{Ref: "refs/heads/main", After: sha, Deleted: true}, "", false},
		{"all-zero after", PushEvent{Ref: "refs/heads/main", After: zero}, "", false},
		{"empty after", PushEvent{Ref: "refs/heads/main"}, "", false},
		{"bare prefix", PushEvent{Ref: "refs/heads/", After: sha}, "", false},
		{"not a ref", PushEvent{Ref: "main", After: sha}, "", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b, ok := tt.e.Branch()
			if b != tt.branch || ok != tt.ok {
				t.Fatalf("Branch() = %q, %v", b, ok)
			}
		})
	}
}

func TestPushMessageFirstLine(t *testing.T) {
	e, err := ParsePush([]byte(`{"ref":"refs/heads/main","after":"x","repository":{"id":5},"head_commit":{"message":"feat: a\n\nbody"}}`))
	if err != nil || e.Message() != "feat: a" || e.Repository.ID != 5 {
		t.Fatalf("%+v %v", e, err)
	}
	if (PushEvent{}).Message() != "" {
		t.Fatal("no head_commit should give an empty message")
	}
}

// The shape GitHub sends for an App installed on "All repositories".
const installationCreatedJSON = `{
  "action": "created",
  "installation": {
    "id": 123456, "client_id": "Iv1.x", "repository_selection": "all",
    "account": {"login": "alice", "id": 1, "type": "User", "site_admin": false}
  },
  "repositories": [
    {"id": 11, "node_id": "R_x", "name": "modulo", "full_name": "alice/modulo", "private": false},
    {"id": 12, "node_id": "R_y", "name": "other", "full_name": "alice/other", "private": true}
  ],
  "requester": null,
  "sender": {"login": "alice"}
}`

func TestParseInstallation(t *testing.T) {
	e, err := ParseInstallation([]byte(installationCreatedJSON))
	if err != nil {
		t.Fatal(err)
	}
	if e.Action != "created" || e.Installation.ID != 123456 || e.Installation.Account.Login != "alice" ||
		e.Installation.Account.Type != "User" || len(e.Repositories) != 2 ||
		e.Repositories[1].FullName != "alice/other" || !e.Repositories[1].Private {
		t.Fatalf("%+v", e)
	}
	for _, bad := range []string{`{`, `{"action":"created"}`, `{"installation":{"id":0}}`} {
		if _, err := ParseInstallation([]byte(bad)); err == nil {
			t.Errorf("ParseInstallation(%s) should fail", bad)
		}
	}
}

func TestParseInstallationRepos(t *testing.T) {
	e, err := ParseInstallationRepos([]byte(`{"action":"removed","installation":{"id":9,"account":{"login":"a","type":"Organization"}},
		"repositories_removed":[{"id":1,"full_name":"a/b","private":false}],"repositories_added":[]}`))
	if err != nil || len(e.RepositoriesRemoved) != 1 || e.RepositoriesRemoved[0].ID != 1 {
		t.Fatalf("%+v %v", e, err)
	}
	if _, err := ParseInstallationRepos([]byte(`{"action":"added"}`)); err == nil {
		t.Fatal("missing installation id should fail")
	}
}

func TestAccountType(t *testing.T) {
	for in, want := range map[string]string{"User": "User", "Organization": "Organization", "Bot": "User", "": "User"} {
		if got := accountType(in); got != want {
			t.Errorf("accountType(%q) = %q", in, got)
		}
	}
}
