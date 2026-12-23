package build

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/ashis05/modulo/contracts"
)

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestDetectMode(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	write(t, filepath.Join(root, "withdf", "Dockerfile"), "FROM scratch")
	write(t, filepath.Join(root, "nodf", "package.json"), "{}")
	write(t, filepath.Join(root, "sub", "deep", "Dockerfile"), "FROM scratch") // only in a subfolder
	write(t, filepath.Join(root, "Dockerfile"), "FROM scratch")
	write(t, filepath.Join(outside, "Dockerfile"), "FROM scratch")
	write(t, filepath.Join(root, "linkdf", "x"), "")
	if err := os.Symlink(filepath.Join(outside, "Dockerfile"), filepath.Join(root, "linkdf", "Dockerfile")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "escape")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("withdf", filepath.Join(root, "inside-link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../../..", filepath.Join(root, "sub", "up")); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name    string
		rootDir string
		mode    contracts.BuildMode
		sub     string // expected context dir relative to the clone
		err     error
	}{
		{"dockerfile at root", "", contracts.BuildModeDockerfile, ".", nil},
		{"dot root", ".", contracts.BuildModeDockerfile, ".", nil},
		{"dockerfile in root_dir", "withdf", contracts.BuildModeDockerfile, "withdf", nil},
		{"no dockerfile", "nodf", contracts.BuildModeRailpack, "nodf", nil},
		{"dockerfile only deeper", "sub", contracts.BuildModeRailpack, "sub", nil},
		{"leading slash is repo relative", "/withdf", contracts.BuildModeDockerfile, "withdf", nil},
		{"symlink staying inside", "inside-link", contracts.BuildModeDockerfile, "withdf", nil},
		{"dockerfile symlinked out is ignored", "linkdf", contracts.BuildModeRailpack, "linkdf", nil},
		{"dotdot", "../x", "", "", ErrRootEscapes},
		{"dotdot in the middle", "withdf/../../x", "", "", ErrRootEscapes},
		{"symlink escaping", "escape", "", "", ErrRootEscapes},
		{"symlink going up", "sub/up", "", "", ErrRootEscapes},
		{"missing", "nope", "", "", ErrRootMissing},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			mode, dir, err := DetectMode(root, c.rootDir)
			if c.err != nil {
				if !errors.Is(err, c.err) {
					t.Fatalf("err = %v, want %v", err, c.err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			real, _ := filepath.EvalSymlinks(root)
			if mode != c.mode || dir != filepath.Join(real, c.sub) {
				t.Fatalf("got %s %s, want %s %s", mode, dir, c.mode, filepath.Join(real, c.sub))
			}
		})
	}
}
