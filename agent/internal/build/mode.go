package build

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/ashis05/modulo/contracts"
)

// ErrRootEscapes means root_dir resolves outside the clone.
var ErrRootEscapes = errors.New("root_dir points outside the repository")

// ErrRootMissing means root_dir does not exist in the repository.
var ErrRootMissing = errors.New("root_dir does not exist in the repository")

// within reports whether path is dir or inside it (both already resolved).
func within(dir, path string) bool {
	rel, err := filepath.Rel(dir, path)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}

// ContextDir resolves <clone>/<rootDir> and refuses anything that ends up
// outside the clone, including through symlinks (filepath.EvalSymlinks then a
// prefix check). The returned path is symlink-free.
func ContextDir(clone, rootDir string) (string, error) {
	realClone, err := filepath.EvalSymlinks(clone)
	if err != nil {
		return "", fmt.Errorf("resolve clone dir: %w", err)
	}
	// A root_dir like "/api" means "api inside the repo", never the host's /api.
	rel := strings.TrimLeft(filepath.FromSlash(rootDir), string(filepath.Separator))
	joined := filepath.Join(realClone, rel) // Join also cleans ".." segments
	if !within(realClone, joined) {
		return "", ErrRootEscapes
	}
	resolved, err := filepath.EvalSymlinks(joined)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", ErrRootMissing
		}
		return "", fmt.Errorf("resolve root_dir: %w", err)
	}
	if !within(realClone, resolved) {
		return "", ErrRootEscapes
	}
	st, err := os.Stat(resolved)
	if err != nil || !st.IsDir() {
		return "", ErrRootMissing
	}
	return resolved, nil
}

// DetectMode picks how to build <clone>/<rootDir>: a Dockerfile in that
// directory wins, anything else goes to Railpack. A Dockerfile that is a
// symlink out of the clone does not count.
func DetectMode(clone, rootDir string) (contracts.BuildMode, string, error) {
	dir, err := ContextDir(clone, rootDir)
	if err != nil {
		return "", "", err
	}
	if p, err := filepath.EvalSymlinks(filepath.Join(dir, "Dockerfile")); err == nil && within(dir, p) {
		if st, err := os.Stat(p); err == nil && st.Mode().IsRegular() {
			return contracts.BuildModeDockerfile, dir, nil
		}
	}
	return contracts.BuildModeRailpack, dir, nil
}
