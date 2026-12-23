// Package github talks to the GitHub API as the Modulo App: it signs the App
// JWT, mints installation tokens scoped to one repo, resolves branch heads and
// sets commit statuses. token.go holds the interface the build handler depends on.
package github

import "context"

// Token is a GitHub installation token. It never prints its value: String,
// GoString and MarshalJSON all give [redacted]. Call Value where the token is
// actually needed (an in-memory http.BasicAuth, never argv, env, URL or log).
type Token struct{ v string }

// NewToken wraps a token string.
func NewToken(v string) Token { return Token{v: v} }

// Value returns the token.
func (t Token) Value() string { return t.v }

// Zero forgets the token. Call it in a defer once the clone is done.
func (t *Token) Zero() { t.v = "" }

func (Token) String() string               { return "[redacted]" }
func (Token) GoString() string             { return "[redacted]" }
func (Token) MarshalJSON() ([]byte, error) { return []byte(`"[redacted]"`), nil }
func (Token) MarshalText() ([]byte, error) { return []byte("[redacted]"), nil }

// TokenMinter creates installation tokens scoped to one repository with read
// access to contents and write access to statuses.
type TokenMinter interface {
	InstallationToken(ctx context.Context, installationID int64, repoName string) (Token, error)
}

// API is everything the build job needs from GitHub. Client implements it.
type API interface {
	TokenMinter
	// HeadCommit resolves a ref (a branch name or a sha) to its commit.
	HeadCommit(ctx context.Context, tok Token, fullName, ref string) (Commit, error)
	// CreateStatus sets a commit status. Callers log its error and carry on.
	CreateStatus(ctx context.Context, tok Token, fullName, sha string, st Status) error
}

// Commit is the part of a commit the build job needs.
type Commit struct {
	SHA     string
	Message string
}

// Status is a commit status.
type Status struct {
	State       string // pending, success, failure, error
	Context     string
	TargetURL   string
	Description string
}
