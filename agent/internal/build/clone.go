package build

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/config"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/transport"
	"github.com/go-git/go-git/v5/plumbing/transport/http"
)

// ErrBranchMoved is returned when the exact commit could not be fetched and
// the branch head is no longer the commit named by the build.
var ErrBranchMoved = errors.New("branch moved")

// ErrRepoAccess means GitHub refused the clone (no access, or the repository
// is gone). It is a handled build failure, not an infrastructure fault.
var ErrRepoAccess = errors.New("cannot read the repository")

// CloneParams describes one clone. The token lives only in memory: it goes
// into http.BasicAuth, never into argv, env, a URL or .git/config.
type CloneParams struct {
	URL    string
	Branch string
	SHA    string
	Dir    string // must not exist or be empty
	Token  string
}

// Clone puts exactly SHA into Dir, with no .git directory afterwards.
//
// Primary path: go-git init + a depth-1 fetch of the exact sha, then checkout.
// GitHub allows fetching a reachable sha. If that fetch fails for any reason
// other than access or cancellation (an assumption), the
// fallback is a depth-1 single-branch clone of Branch, and the build is
// refused with ErrBranchMoved if the head is not SHA.
func Clone(ctx context.Context, p CloneParams) error {
	auth := &http.BasicAuth{Username: "x-access-token", Password: p.Token}
	err := cloneExact(ctx, p, auth)
	if err != nil {
		if ctx.Err() != nil || isAccessErr(err) {
			return classify(err)
		}
		// Documented fallback: shallow clone of the branch, verify its head.
		if rerr := os.RemoveAll(p.Dir); rerr != nil {
			return fmt.Errorf("reset clone dir: %w", rerr)
		}
		if err := cloneBranch(ctx, p, auth); err != nil {
			return classify(err)
		}
	}
	// History is not needed and the token never reached .git/config anyway.
	if err := os.RemoveAll(filepath.Join(p.Dir, ".git")); err != nil {
		return fmt.Errorf("remove .git: %w", err)
	}
	return nil
}

func cloneExact(ctx context.Context, p CloneParams, auth *http.BasicAuth) error {
	repo, err := git.PlainInit(p.Dir, false)
	if err != nil {
		return fmt.Errorf("init clone dir: %w", err)
	}
	if _, err := repo.CreateRemote(&config.RemoteConfig{Name: "origin", URLs: []string{p.URL}}); err != nil {
		return fmt.Errorf("add remote: %w", err)
	}
	err = repo.FetchContext(ctx, &git.FetchOptions{
		RemoteName: "origin",
		RefSpecs:   []config.RefSpec{config.RefSpec(p.SHA + ":refs/modulo/build")},
		Depth:      1,
		Auth:       auth,
		Tags:       git.NoTags,
		Force:      true,
	})
	if err != nil && !errors.Is(err, git.NoErrAlreadyUpToDate) {
		return err
	}
	wt, err := repo.Worktree()
	if err != nil {
		return fmt.Errorf("worktree: %w", err)
	}
	if err := wt.Checkout(&git.CheckoutOptions{Hash: plumbing.NewHash(p.SHA), Force: true}); err != nil {
		return fmt.Errorf("checkout %s: %w", p.SHA, err)
	}
	return nil
}

func cloneBranch(ctx context.Context, p CloneParams, auth *http.BasicAuth) error {
	repo, err := git.PlainCloneContext(ctx, p.Dir, false, &git.CloneOptions{
		URL:           p.URL,
		Auth:          auth,
		ReferenceName: plumbing.NewBranchReferenceName(p.Branch),
		SingleBranch:  true,
		Depth:         1,
		Tags:          git.NoTags,
	})
	if err != nil {
		return err
	}
	head, err := repo.Head()
	if err != nil {
		return fmt.Errorf("read head: %w", err)
	}
	if head.Hash().String() != p.SHA {
		return ErrBranchMoved
	}
	return nil
}

func isAccessErr(err error) bool {
	return errors.Is(err, transport.ErrAuthenticationRequired) ||
		errors.Is(err, transport.ErrAuthorizationFailed) ||
		errors.Is(err, transport.ErrRepositoryNotFound)
}

// classify turns go-git errors into ErrRepoAccess or leaves them as
// infrastructure faults.
func classify(err error) error {
	if isAccessErr(err) {
		return fmt.Errorf("%w: %v", ErrRepoAccess, err)
	}
	return err
}
