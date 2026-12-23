package snapshot

import (
	"crypto/sha256"
	"errors"
	"hash"
	"io"
	"path/filepath"
	"regexp"
	"strings"
)

// Names inside the directory. A file is always <uuid>.dump.age; while it is being
// written it is <uuid>.dump.age.tmp.
var (
	finalNameRe = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}\.dump\.age$`)
	tmpNameRe   = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}\.dump\.age\.tmp$`)
)

// ErrBadDir is a snapshot directory that is not a clean absolute path.
var ErrBadDir = errors.New("snapshot: the directory must be an absolute path without ..")

// ErrBadName is a file name that is not one the writer generates.
var ErrBadName = errors.New("snapshot: not a snapshot file name")

// checkDir accepts only an absolute path with no ".." element, not the root.
func checkDir(dir string) error {
	if dir == "" || !filepath.IsAbs(dir) || strings.ContainsRune(dir, 0) {
		return ErrBadDir
	}
	for _, part := range strings.Split(dir, "/") {
		if part == ".." {
			return ErrBadDir
		}
	}
	if filepath.Clean(dir) == string(filepath.Separator) {
		return ErrBadDir
	}
	return nil
}

// pathIn joins name onto dir after checking that name is exactly one of the
// shapes the writer produces (so no separator, no "..", no surprise) and that
// the result is a direct child of dir.
func pathIn(dir, name string) (string, error) {
	if err := checkDir(dir); err != nil {
		return "", err
	}
	if !finalNameRe.MatchString(name) && !tmpNameRe.MatchString(name) {
		return "", ErrBadName
	}
	root := filepath.Clean(dir)
	p := filepath.Join(root, name)
	if filepath.Dir(p) != root {
		return "", ErrBadName
	}
	return p, nil
}

// errTooLarge means the dump passed the per-snapshot cap. The writer stops, the
// helper is killed and the file is removed.
var errTooLarge = errors.New("snapshot: the dump is over the size limit")

// capWriter counts plain bytes and fails past max.
type capWriter struct {
	w   io.Writer
	max int64
	n   int64
}

func (c *capWriter) Write(p []byte) (int, error) {
	if c.n+int64(len(p)) > c.max {
		return 0, errTooLarge
	}
	n, err := c.w.Write(p)
	c.n += int64(n)
	return n, err
}

// hashWriter counts and hashes what reaches the file (the ciphertext).
type hashWriter struct {
	w io.Writer
	h hash.Hash
	n int64
}

func newHashWriter(w io.Writer) *hashWriter { return &hashWriter{w: w, h: sha256.New()} }

func (h *hashWriter) Write(p []byte) (int, error) {
	n, err := h.w.Write(p)
	h.h.Write(p[:n])
	h.n += int64(n)
	return n, err
}

// Error is a failure with a fixed code. Its text is the code and nothing else, so
// it can be logged and stored as is. Codes are the backup helper's (dump_failed,
// db_unavailable, rls_forced, timeout, interrupted, internal) plus the ones below.
type Error struct{ Code string }

func (e *Error) Error() string { return "snapshot failed: " + e.Code }

// Is lets errors.Is match two Errors by code.
func (e *Error) Is(target error) bool {
	t, ok := target.(*Error)
	return ok && t.Code == e.Code
}

// Codes of Error beyond the backup helper's.
const (
	CodeNoKey         = "no_key"         // the agent's age identity could not be built
	CodeNotFound      = "not_found"      // the database, app or snapshot is not as the request said
	CodeNotReady      = "not_ready"      // the database is not running (status is not ready)
	CodeDisk          = "disk"           // the file could not be written
	CodeNotConfigured = "not_configured" // no Docker client, secrets or directory
)

func fail(code string) error { return &Error{Code: code} }
