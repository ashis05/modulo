package moduloyml

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"strings"
	"syscall"
)

// ErrNotFound means the checkout has no modulo.yml (the normal case).
var ErrNotFound = errors.New("modulo.yml not found")

// Found says which file Open picked. On a hard error about the file, Name is
// that file; it is empty when no file was involved.
type Found struct {
	// Name is the file that was opened: always FileName.
	Name string
}

// Open opens the repo config file (modulo.yml) inside repoDir/rootDir without
// trusting the checkout. A hard problem with the file (symlink, not a regular
// file, too large) is returned as is.
// rootDir comes from the app row ("" or "." for the repo root). It must be a
// relative path with no ".."; no component of it, and not the file itself, may
// be a symlink; the file must be a regular file no larger than MaxBytesV2. All
// lookups go through os.Root, so nothing can resolve outside repoDir. The
// file is opened non-blocking so a FIFO can never hang the build. Callers pass
// the result to ParseNamed and close it.
func Open(repoDir, rootDir string) (*os.File, Found, error) {
	rel, err := cleanRootDir(rootDir)
	if err != nil {
		return nil, Found{}, err
	}
	root, err := os.OpenRoot(repoDir)
	if err != nil {
		return nil, Found{}, fmt.Errorf("moduloyml: open checkout: %w", err)
	}
	defer root.Close()

	cur := ""
	if rel != "." {
		for _, part := range strings.Split(rel, "/") {
			cur = path.Join(cur, part)
			if err := mustBeReal(root, cur, true); err != nil {
				return nil, Found{}, err
			}
		}
	}
	f, err := openIn(root, cur, FileName)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return nil, Found{}, ErrNotFound
		}
		return nil, Found{Name: FileName}, err
	}
	return f, Found{Name: FileName}, nil
}

// openIn opens one config file name in dir (relative to root).
func openIn(root *os.Root, dir, name string) (*os.File, error) {
	file := path.Join(dir, name)
	if err := mustBeReal(root, file, false); err != nil {
		return nil, err
	}
	f, err := root.OpenFile(file, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("moduloyml: open %s: %w", name, err)
	}
	st, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, fmt.Errorf("moduloyml: stat %s: %w", name, err)
	}
	if !st.Mode().IsRegular() {
		f.Close()
		return nil, fmt.Errorf("moduloyml: %s is not a regular file", name)
	}
	// The larger version 2 limit is the hard cap here; ParseFile and ParseNamed
	// apply the limit of the file's own version (8 KiB for version 1).
	if st.Size() > MaxBytesV2 {
		f.Close()
		return nil, fmt.Errorf("moduloyml: %s is larger than %d KiB", name, MaxBytesV2/1024)
	}
	return f, nil
}

// mustBeReal checks that p exists and is a plain directory (wantDir) or a
// regular file, never a symlink or special file.
func mustBeReal(root *os.Root, p string, wantDir bool) error {
	st, err := root.Lstat(p)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return ErrNotFound
		}
		return fmt.Errorf("moduloyml: %w", err)
	}
	m := st.Mode()
	switch {
	case m&fs.ModeSymlink != 0:
		return fmt.Errorf("moduloyml: %q is a symlink, which is not allowed", p)
	case wantDir && !m.IsDir():
		return fmt.Errorf("moduloyml: %q is not a directory", p)
	case !wantDir && !m.IsRegular():
		return fmt.Errorf("moduloyml: %q is not a regular file", p)
	}
	return nil
}

func cleanRootDir(rootDir string) (string, error) {
	if rootDir == "" {
		return ".", nil
	}
	if strings.ContainsRune(rootDir, 0) || strings.HasPrefix(rootDir, "/") || strings.Contains(rootDir, "\\") {
		return "", errors.New("moduloyml: root directory must be a relative path")
	}
	for _, part := range strings.Split(rootDir, "/") {
		if part == ".." {
			return "", errors.New("moduloyml: root directory must not contain ..")
		}
	}
	return path.Clean(rootDir), nil
}
