package moduloyml

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

const good = "databases:\n  postgres: 18\n"

func write(t *testing.T, p, s string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(s), 0o644); err != nil {
		t.Fatal(err)
	}
}

func openOK(t *testing.T, repo, rootDir string) string {
	t.Helper()
	f, _, err := Open(repo, rootDir)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer f.Close()
	b, _ := io.ReadAll(f)
	return string(b)
}

func TestOpenRootAndSubdir(t *testing.T) {
	repo := t.TempDir()
	write(t, filepath.Join(repo, "modulo.yml"), good)
	write(t, filepath.Join(repo, "apps/web/modulo.yml"), "version: 1\n")
	for _, rd := range []string{"", ".", "./"} {
		if got := openOK(t, repo, rd); got != good {
			t.Fatalf("%q: %q", rd, got)
		}
	}
	for _, rd := range []string{"apps/web", "apps/web/", "./apps//web"} {
		if got := openOK(t, repo, rd); got != "version: 1\n" {
			t.Fatalf("%q: %q", rd, got)
		}
	}
}

func TestOpenNotFound(t *testing.T) {
	repo := t.TempDir()
	if err := os.Mkdir(filepath.Join(repo, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, rd := range []string{"", "sub", "missing", "missing/deeper"} {
		if _, _, err := Open(repo, rd); !errors.Is(err, ErrNotFound) {
			t.Fatalf("%q: %v", rd, err)
		}
	}
	// .yaml is not looked for, under either name.
	write(t, filepath.Join(repo, "modulo.yaml"), good)
	write(t, filepath.Join(repo, "Modulo.yml"), good)
	if _, _, err := Open(repo, ""); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
}

func TestOpenRejectsBadRootDir(t *testing.T) {
	repo := t.TempDir()
	write(t, filepath.Join(filepath.Dir(repo), "modulo.yml"), good)
	for _, rd := range []string{"..", "../", "a/../..", "../x", "a/../../x", "/etc", "/", "a\\..\\b", "a\x00b", "sub/../.."} {
		f, _, err := Open(repo, rd)
		if err == nil {
			f.Close()
			t.Fatalf("%q accepted", rd)
		}
		if errors.Is(err, ErrNotFound) {
			t.Fatalf("%q reported as not found, want a hard error", rd)
		}
	}
}

func TestOpenSymlinkedFile(t *testing.T) {
	repo, outside := t.TempDir(), t.TempDir()
	write(t, filepath.Join(outside, "secret"), good)
	if err := os.Symlink(filepath.Join(outside, "secret"), filepath.Join(repo, "modulo.yml")); err != nil {
		t.Fatal(err)
	}
	if _, _, err := Open(repo, ""); err == nil || errors.Is(err, ErrNotFound) {
		t.Fatalf("got %v", err)
	}
	// A symlink to a file inside the repo is refused too.
	repo2 := t.TempDir()
	write(t, filepath.Join(repo2, "real.yml"), good)
	if err := os.Symlink("real.yml", filepath.Join(repo2, "modulo.yml")); err != nil {
		t.Fatal(err)
	}
	if _, _, err := Open(repo2, ""); err == nil {
		t.Fatal("inner symlink accepted")
	}
}

func TestOpenSymlinkedRootDirEscape(t *testing.T) {
	repo, outside := t.TempDir(), t.TempDir()
	write(t, filepath.Join(outside, "modulo.yml"), good)
	if err := os.Symlink(outside, filepath.Join(repo, "app")); err != nil {
		t.Fatal(err)
	}
	for _, rd := range []string{"app", "app/", "./app"} {
		if f, _, err := Open(repo, rd); err == nil {
			f.Close()
			t.Fatalf("%q escaped the checkout", rd)
		}
	}
	// A nested component that is a symlink to a sibling inside the repo.
	write(t, filepath.Join(repo, "real/modulo.yml"), good)
	if err := os.MkdirAll(filepath.Join(repo, "x"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../real", filepath.Join(repo, "x/link")); err != nil {
		t.Fatal(err)
	}
	if f, _, err := Open(repo, "x/link"); err == nil {
		f.Close()
		t.Fatal("symlinked component accepted")
	}
}

func TestOpenSymlinkToParentLoop(t *testing.T) {
	repo := t.TempDir()
	if err := os.Symlink(".", filepath.Join(repo, "loop")); err != nil {
		t.Fatal(err)
	}
	if f, _, err := Open(repo, "loop/loop/loop"); err == nil {
		f.Close()
		t.Fatal("accepted")
	}
}

func TestOpenRepoDirItselfMayBeSymlink(t *testing.T) {
	// The checkout directory is the agent's own; only its content is untrusted.
	real := t.TempDir()
	write(t, filepath.Join(real, "modulo.yml"), good)
	link := filepath.Join(t.TempDir(), "co")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	if got := openOK(t, link, ""); got != good {
		t.Fatal(got)
	}
}

func TestOpenDirectoryNamedModuloYml(t *testing.T) {
	repo := t.TempDir()
	if err := os.Mkdir(filepath.Join(repo, "modulo.yml"), 0o755); err != nil {
		t.Fatal(err)
	}
	if f, _, err := Open(repo, ""); err == nil || errors.Is(err, ErrNotFound) {
		if f != nil {
			f.Close()
		}
		t.Fatalf("got %v", err)
	}
}

func TestOpenRootDirIsAFile(t *testing.T) {
	repo := t.TempDir()
	write(t, filepath.Join(repo, "app"), "x")
	if f, _, err := Open(repo, "app"); err == nil || errors.Is(err, ErrNotFound) {
		if f != nil {
			f.Close()
		}
		t.Fatalf("got %v", err)
	}
}

func TestOpenFIFO(t *testing.T) {
	repo := t.TempDir()
	if err := syscall.Mkfifo(filepath.Join(repo, "modulo.yml"), 0o644); err != nil {
		t.Skip("mkfifo:", err)
	}
	done := make(chan error, 1)
	go func() {
		f, _, err := Open(repo, "")
		if f != nil {
			f.Close()
		}
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil || errors.Is(err, ErrNotFound) {
			t.Fatalf("got %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Open blocked on a FIFO")
	}
}

func TestOpenFIFOInRootDirPath(t *testing.T) {
	repo := t.TempDir()
	if err := syscall.Mkfifo(filepath.Join(repo, "app"), 0o644); err != nil {
		t.Skip("mkfifo:", err)
	}
	if f, _, err := Open(repo, "app"); err == nil {
		f.Close()
		t.Fatal("accepted")
	}
}

func TestOpenOversized(t *testing.T) {
	repo := t.TempDir()
	write(t, filepath.Join(repo, "modulo.yml"), "# "+strings.Repeat("x", 17*1024))
	if f, _, err := Open(repo, ""); err == nil || errors.Is(err, ErrNotFound) {
		if f != nil {
			f.Close()
		}
		t.Fatalf("got %v", err)
	}
}

// Open lets a file up to the version 2 limit through; the version 1 rules still
// refuse a version 1 file over 8 KiB, with the same message as before.
func TestOpenBetweenTheTwoLimits(t *testing.T) {
	repo := t.TempDir()
	write(t, filepath.Join(repo, "modulo.yml"), "version: 1\n# "+strings.Repeat("x", 9*1024)+"\n")
	f, _, err := Open(repo, "")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, ps := ParseFile(f, off, FileName); len(ps) != 1 || !strings.Contains(ps[0].Msg, "larger than 8 KiB") {
		t.Fatalf("problems %v", ps)
	}
}

func TestOpenThenParse(t *testing.T) {
	repo := t.TempDir()
	write(t, filepath.Join(repo, "svc/modulo.yml"), good)
	f, _, err := Open(repo, "svc")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	spec, ps := Parse(f, off)
	if len(ps) != 0 || len(spec.Databases) != 1 || spec.Databases[0].Name != "postgres" {
		t.Fatalf("%+v %v", spec, ps)
	}
}

func TestOpenMissingRepoDir(t *testing.T) {
	if _, _, err := Open(filepath.Join(t.TempDir(), "nope"), ""); err == nil || errors.Is(err, ErrNotFound) {
		t.Fatalf("got %v", err)
	}
}

func openFound(t *testing.T, repo string) (string, Found) {
	t.Helper()
	f, found, err := Open(repo, "")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer f.Close()
	b, _ := io.ReadAll(f)
	return string(b), found
}

// TestOpenPresentOrAbsent: modulo.yml is the only name; the older names are
// not read.
func TestOpenPresentOrAbsent(t *testing.T) {
	repo := t.TempDir()
	write(t, filepath.Join(repo, "modulo.yml"), "# modulo\n")
	got, found := openFound(t, repo)
	if found.Name != "modulo.yml" || got != "# modulo\n" {
		t.Fatalf("used %q (content %q)", found.Name, got)
	}
	for _, old := range []string{"modulo.yaml", "Modulo.yml"} {
		other := t.TempDir()
		write(t, filepath.Join(other, old), good)
		if _, _, err := Open(other, ""); !errors.Is(err, ErrNotFound) {
			t.Fatalf("%s must not be read, got %v", old, err)
		}
	}
}

func TestOpenAliasNeither(t *testing.T) {
	if _, _, err := Open(t.TempDir(), ""); !errors.Is(err, ErrNotFound) {
		t.Fatalf("got %v", err)
	}
}

// A golden parse using modulo.yml as the file name.
func TestOpenThenParseModuloYml(t *testing.T) {
	repo := t.TempDir()
	write(t, filepath.Join(repo, "modulo.yml"), "version: 1\ndatabases:\n  postgres: 18\n  cache: {type: redis}\n")
	f, found, err := Open(repo, "")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	spec, probs := ParseNamed(f, off, found.Name)
	if len(probs) != 0 || len(spec.Databases) != 2 || found.Name != "modulo.yml" {
		t.Fatalf("%+v %v", spec, probs)
	}
	_, ps := ParseNamed(strings.NewReader("ports: [80]\n"), off, "modulo.yml")
	if len(ps) != 1 || !strings.HasPrefix(ps[0].String(), "modulo.yml: line 1: unknown key `ports`. modulo.yml cannot set") {
		t.Fatalf("%v", ps)
	}
}
