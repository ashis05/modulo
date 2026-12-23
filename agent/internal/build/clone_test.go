package build

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func gitRun(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// The clone needs the git binary only to build the fixture repo and to serve
// file:// (go-git's file transport runs git-upload-pack).
func fixture(t *testing.T) (url, first, second string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git binary not available")
	}
	repo := t.TempDir()
	gitRun(t, repo, "init", "-q", "-b", "main")
	gitRun(t, repo, "config", "uploadpack.allowAnySHA1InWant", "true")
	if err := os.WriteFile(filepath.Join(repo, "a.txt"), []byte("one"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitRun(t, repo, "add", ".")
	gitRun(t, repo, "commit", "-q", "-m", "one")
	first = gitRun(t, repo, "rev-parse", "HEAD")
	if err := os.WriteFile(filepath.Join(repo, "a.txt"), []byte("two"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitRun(t, repo, "commit", "-qam", "two")
	second = gitRun(t, repo, "rev-parse", "HEAD")
	return "file://" + repo, first, second
}

func TestCloneExactShaRemovesDotGit(t *testing.T) {
	url, first, _ := fixture(t)
	dir := filepath.Join(t.TempDir(), "src")
	err := Clone(context.Background(), CloneParams{URL: url, Branch: "main", SHA: first, Dir: dir, Token: "ghs_x"})
	if err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(filepath.Join(dir, "a.txt"))
	if string(b) != "one" {
		t.Fatalf("checked out %q, want the first commit's content", b)
	}
	if _, err := os.Stat(filepath.Join(dir, ".git")); !os.IsNotExist(err) {
		t.Fatal(".git must be removed")
	}
}

func TestCloneHeadSha(t *testing.T) {
	url, _, second := fixture(t)
	dir := filepath.Join(t.TempDir(), "src")
	if err := Clone(context.Background(), CloneParams{URL: url, Branch: "main", SHA: second, Dir: dir, Token: "ghs_x"}); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(filepath.Join(dir, "a.txt"))
	if string(b) != "two" {
		t.Fatalf("got %q", b)
	}
}

func TestCloneBranchMovedFallback(t *testing.T) {
	url, first, _ := fixture(t)
	// A sha that does not exist: the exact fetch fails, the fallback sees a
	// different head and refuses.
	bogus := strings.Repeat("1", 40)
	_ = first
	err := Clone(context.Background(), CloneParams{URL: url, Branch: "main", SHA: bogus, Dir: filepath.Join(t.TempDir(), "src"), Token: "ghs_x"})
	if !errors.Is(err, ErrBranchMoved) {
		t.Fatalf("err = %v, want ErrBranchMoved", err)
	}
}
