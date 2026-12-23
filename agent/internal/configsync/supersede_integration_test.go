//go:build integration

package configsync_test

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/ashis05/modulo/agent/internal/queue"
	"github.com/ashis05/modulo/agent/internal/testdb"
	"github.com/google/uuid"
)

// A newer push replaces a request still waiting for an older commit, even when
// the newer push itself leads to no request.
func TestNewerInvalidPushSupersedesAPendingRequest(t *testing.T) {
	e := newEnv(t)
	e.files["modulo.yml"] = goodV2
	now := time.Now()
	if err := e.run(sha1, e.delivery(sha1, 9999, "stranger", now)); err != nil {
		t.Fatal(err)
	}
	if r := e.request(sha1); r == nil || r.Status != "pending" {
		t.Fatalf("setup: %+v", r)
	}
	e.files["modulo.yml"] = "version: 2\napps:\n  shop:\n    env: {A: b}\n" // invalid
	if err := e.run(sha2, e.delivery(sha2, 5001, e.adminL, now.Add(time.Second))); err != nil {
		t.Fatal(err)
	}
	if e.source().Status != "invalid" {
		t.Fatalf("source %+v", e.source())
	}
	if r := e.request(sha1); r.Status != "superseded" {
		t.Fatalf("older request is %q, want superseded", r.Status)
	}
	if e.request(sha2) != nil {
		t.Fatal("an invalid file made a request")
	}
}

func TestNewerPushWithAnEmptyPlanSupersedesAPendingRequest(t *testing.T) {
	e := newEnv(t)
	e.files["modulo.yml"] = goodV2
	now := time.Now()
	if err := e.run(sha1, e.delivery(sha1, 9999, "stranger", now)); err != nil {
		t.Fatal(err)
	}
	if r := e.request(sha1); r == nil || r.Status != "pending" {
		t.Fatalf("setup: %+v", r)
	}
	e.files["modulo.yml"] = "version: 2\n" // declares nothing and there are no apps: an empty plan
	if err := e.run(sha2, e.delivery(sha2, 5001, e.adminL, now.Add(time.Second))); err != nil {
		t.Fatal(err)
	}
	if r := e.request(sha1); r.Status != "superseded" {
		t.Fatalf("older request is %q, want superseded", r.Status)
	}
	if e.request(sha2) != nil {
		t.Fatalf("an empty plan made a request %+v", e.request(sha2))
	}
}

// An older push that is processed late never supersedes a newer request.
func TestOlderLatePushDoesNotSupersedeANewerPendingRequest(t *testing.T) {
	e := newEnv(t)
	e.files["modulo.yml"] = goodV2
	now := time.Now()
	older := e.delivery(sha1, 5001, e.adminL, now.Add(-time.Minute))
	newer := e.delivery(sha2, 9999, "stranger", now)
	if err := e.run(sha2, newer); err != nil {
		t.Fatal(err)
	}
	e.files["modulo.yml"] = "version: 2\napps:\n  shop:\n    env: {A: b}\n"
	if err := e.run(sha1, older); err != nil {
		t.Fatal(err)
	}
	if r := e.request(sha2); r == nil || r.Status != "pending" {
		t.Fatalf("newer request %+v", r)
	}
}

func TestDeliveryCommitThatIsNotTheJobsCommitIsRefused(t *testing.T) {
	e := newEnv(t)
	e.files["modulo.yml"] = goodV2
	d := e.delivery(sha2, 5001, e.adminL, time.Now()) // the delivery is for sha2
	err := e.run(sha1, d)                             // the job says sha1
	if err == nil || !queue.IsPermanent(err) {
		t.Fatalf("err = %v, want a permanent error", err)
	}
	if e.count(`SELECT 1 FROM change_requests`) != 0 {
		t.Fatal("a mismatched job recorded a request")
	}
}

// Who pushed, through the connected path: every odd pusher is a member, so the
// request waits and nothing is applied.
func TestOddPushersWaitThroughConfigSync(t *testing.T) {
	e := newEnv(t)
	e.files["modulo.yml"] = goodV2
	person := func(githubID int64, role string, blocked bool) (uuid.UUID, string) {
		id := testdb.User(t, e.pool, false)
		var login string
		if err := e.pool.QueryRow(context.Background(), `SELECT login FROM users WHERE id = $1`, id).Scan(&login); err != nil {
			t.Fatal(err)
		}
		if _, err := e.pool.Exec(context.Background(), `INSERT INTO accounts (user_id, provider_id, account_id) VALUES ($1, 'github', $2)`, id, fmt.Sprint(githubID)); err != nil {
			t.Fatal(err)
		}
		if role != "" {
			testdb.Member(t, e.pool, e.proj, id, role)
		}
		if blocked {
			testdb.Block(t, e.pool, id)
		}
		return id, login
	}
	_, blockedLogin := person(5003, "admin", true)
	_, devLogin := person(5004, "developer", false)
	_, outLogin := person(5005, "", false)
	type sender struct {
		id            int64
		login, typ    string
		pusher        string
		noSenderAtAll bool
	}
	cases := []struct {
		name string
		s    sender
	}{
		{"unknown sender", sender{9999, "stranger", "User", "stranger", false}},
		{"no sender at all", sender{noSenderAtAll: true}},
		{"a bot with an admin's id", sender{5001, e.adminL, "Bot", e.adminL, false}},
		{"a [bot] login", sender{5001, "x[bot]", "User", "x[bot]", false}},
		{"ghost", sender{5001, "ghost", "User", "ghost", false}},
		{"pusher differs from sender", sender{5001, e.adminL, "User", "someone-else", false}},
		{"blocked admin", sender{5003, blockedLogin, "User", blockedLogin, false}},
		{"developer", sender{5004, devLogin, "User", devLogin, false}},
		{"user outside the project", sender{5005, outLogin, "User", outLogin, false}},
	}
	now := time.Now()
	for i, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			commit := fmt.Sprintf("%040x", 100+i)
			payload := map[string]any{
				"ref": "refs/heads/main", "after": commit, "repository": map[string]any{"id": 101},
				"head_commit": map[string]any{"message": "m"},
			}
			if !c.s.noSenderAtAll {
				payload["sender"] = map[string]any{"id": c.s.id, "login": c.s.login, "type": c.s.typ}
				payload["pusher"] = map[string]any{"name": c.s.pusher}
			}
			b, _ := json.Marshal(payload)
			did := uuid.New()
			if _, err := e.pool.Exec(context.Background(),
				`INSERT INTO github_deliveries (delivery_id, event, payload, received_at) VALUES ($1, 'push', $2, $3)`,
				did, b, now.Add(time.Duration(i+1)*time.Second)); err != nil {
				t.Fatal(err)
			}
			if err := e.run(commit, did); err != nil {
				t.Fatal(err)
			}
			r := e.request(commit)
			if r == nil || r.Status != "pending" || r.DecidedBy != nil || r.Decided {
				t.Fatalf("request %+v, want pending and undecided", r)
			}
			if r.By != nil && *r.By == e.admin {
				t.Fatal("the request is recorded as the admin's")
			}
			if e.count(`SELECT 1 FROM jobs WHERE type = 'change_apply'`) != 0 {
				t.Fatal("an odd pusher's push was applied")
			}
		})
	}
}
