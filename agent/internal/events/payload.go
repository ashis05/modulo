package events

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// The shapes below are the parts of GitHub's webhook payloads Modulo reads.
// Notably, repository entries in installation and installation_repositories
// payloads carry id, name, full_name and private, but NOT default_branch.

type account struct {
	Login string `json:"login"`
	Type  string `json:"type"`
}

type installation struct {
	ID          int64      `json:"id"`
	Account     account    `json:"account"`
	SuspendedAt *time.Time `json:"suspended_at"`
}

type repo struct {
	ID       int64  `json:"id"`
	FullName string `json:"full_name"`
	Private  bool   `json:"private"`
}

// InstallationEvent is the payload of an "installation" event.
type InstallationEvent struct {
	Action       string       `json:"action"`
	Installation installation `json:"installation"`
	Repositories []repo       `json:"repositories"`
}

// InstallationReposEvent is the payload of "installation_repositories".
type InstallationReposEvent struct {
	Action              string       `json:"action"`
	Installation        installation `json:"installation"`
	RepositoriesAdded   []repo       `json:"repositories_added"`
	RepositoriesRemoved []repo       `json:"repositories_removed"`
}

// PushEvent is the payload of a "push" event.
type PushEvent struct {
	Ref        string `json:"ref"`
	After      string `json:"after"`
	Deleted    bool   `json:"deleted"`
	Repository struct {
		ID int64 `json:"id"`
	} `json:"repository"`
	HeadCommit *struct {
		Message string `json:"message"`
	} `json:"head_commit"`
	// Sender is the GitHub account GitHub says caused the push (signed payload).
	Sender struct {
		ID    int64  `json:"id"`
		Login string `json:"login"`
		Type  string `json:"type"`
	} `json:"sender"`
	Pusher struct {
		Name string `json:"name"`
	} `json:"pusher"`
}

// ParseInstallation decodes and sanity-checks an installation payload.
func ParseInstallation(b []byte) (InstallationEvent, error) {
	var e InstallationEvent
	if err := json.Unmarshal(b, &e); err != nil {
		return e, fmt.Errorf("decode installation event: %w", err)
	}
	if e.Installation.ID <= 0 {
		return e, fmt.Errorf("installation event has no installation id")
	}
	return e, nil
}

// ParseInstallationRepos decodes an installation_repositories payload.
func ParseInstallationRepos(b []byte) (InstallationReposEvent, error) {
	var e InstallationReposEvent
	if err := json.Unmarshal(b, &e); err != nil {
		return e, fmt.Errorf("decode installation_repositories event: %w", err)
	}
	if e.Installation.ID <= 0 {
		return e, fmt.Errorf("installation_repositories event has no installation id")
	}
	return e, nil
}

// ParsePush decodes a push payload.
func ParsePush(b []byte) (PushEvent, error) {
	var e PushEvent
	if err := json.Unmarshal(b, &e); err != nil {
		return e, fmt.Errorf("decode push event: %w", err)
	}
	return e, nil
}

// accountType maps GitHub's account type onto the two values the schema
// allows.
func accountType(t string) string {
	if t == "Organization" {
		return "Organization"
	}
	return "User"
}

const zeroSha = "0000000000000000000000000000000000000000"

// Branch decides whether a push should build. It returns the branch name and
// true for a push that created or updated a branch; false for a deleted
// branch, a tag or other ref, or an all-zero "after".
func (e PushEvent) Branch() (string, bool) {
	const prefix = "refs/heads/"
	if e.Deleted || !strings.HasPrefix(e.Ref, prefix) || len(e.Ref) == len(prefix) {
		return "", false
	}
	if e.After == "" || e.After == zeroSha {
		return "", false
	}
	return strings.TrimPrefix(e.Ref, prefix), true
}

// Message is the first line of the head commit message.
func (e PushEvent) Message() string {
	if e.HeadCommit == nil {
		return ""
	}
	first, _, _ := strings.Cut(e.HeadCommit.Message, "\n")
	return strings.TrimSpace(first)
}

// defaultBranchPlaceholder is stored for repos first seen through a webhook,
// whose payload lacks default_branch. UpsertRepo never overwrites a stored
// value; the panel's create-app flow (3.3) reads the real default from the
// GitHub API when a user picks the repo.
const defaultBranchPlaceholder = "main"
