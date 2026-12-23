package prune

import (
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestPruneTmp(t *testing.T) {
	root := t.TempDir()
	write := func(rel string, size int, age time.Duration) string {
		p := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, make([]byte, size), 0o644); err != nil {
			t.Fatal(err)
		}
		old := time.Now().Add(-age)
		if err := os.Chtimes(p, old, old); err != nil {
			t.Fatal(err)
		}
		return p
	}
	oldFile := write("mise/cache/old.bin", 1000, 8*24*time.Hour)
	newFile := write("mise/cache/new.bin", 10, time.Hour)
	dockerCfg := write(".docker/config.json", 5, 30*24*time.Hour)
	emptied := write("railpack/gone/old.txt", 200, 9*24*time.Hour)
	// Directories age too: make the emptied dir old as well.
	oldDir := time.Now().Add(-9 * 24 * time.Hour)
	_ = os.Chtimes(filepath.Dir(emptied), oldDir, oldDir)
	// A symlink is judged by its own age and never followed.
	outside := filepath.Join(t.TempDir(), "keep.txt")
	if err := os.WriteFile(outside, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "link")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}

	freed, err := PruneTmp(root, time.Now().Add(-TmpMaxAge), slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	if freed != 1200 {
		t.Errorf("freed = %d, want 1200", freed)
	}
	exists := func(p string) bool { _, err := os.Lstat(p); return err == nil }
	if exists(oldFile) {
		t.Error("old file survived")
	}
	if !exists(newFile) {
		t.Error("new file was removed")
	}
	if !exists(dockerCfg) {
		t.Error(".docker was touched")
	}
	if exists(filepath.Dir(emptied)) {
		t.Error("emptied old directory survived")
	}
	if !exists(link) {
		t.Error("fresh symlink removed")
	}
	if !exists(outside) {
		t.Error("symlink target was removed")
	}
	if !exists(root) {
		t.Error("root removed")
	}
}
