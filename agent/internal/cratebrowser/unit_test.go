package cratebrowser

import (
	"strings"
	"testing"
)

func TestValidKey(t *testing.T) {
	good := []string{"a", "dir/file.txt", "a b/ü/日本.txt", "..", "a/../b", strings.Repeat("k", 1024)}
	for _, k := range good {
		if !validKey(k, false) {
			t.Errorf("rejected %q", k)
		}
	}
	bad := []string{"", "/a", "a\x00", "a\x1f", "a\x7f", "a\u0080", "a\u009f", "\xff", strings.Repeat("k", 1025)}
	for _, k := range bad {
		if validKey(k, false) {
			t.Errorf("accepted %q", k)
		}
	}
	if !validKey("", true) {
		t.Error("the root prefix must be valid")
	}
	if validFolderName("a/b") || validFolderName("") || !validFolderName("ok") || validFolderName(strings.Repeat("x", 256)) {
		t.Error("folder names")
	}
}

func TestPreviewType(t *testing.T) {
	cases := []struct {
		stored, key, want string
		ok                bool
	}{
		{"image/png", "a.png", "image/png", true},
		{"IMAGE/PNG; x=y", "a", "image/png", true},
		{"text/plain", "a.txt", "text/plain; charset=utf-8", true},
		{"application/json", "a", "application/json", true},
		{"application/pdf", "a", "", false},
		{"application/octet-stream", "a.JSON", "application/json", true},
		{"", "a.jpeg", "image/jpeg", true},
		{"text/html", "a.html", "", false},
		{"text/html", "a.png", "", false}, // the stored type wins over the extension
		{"image/svg+xml", "a.svg", "", false},
		{"application/xml", "a.xml", "", false},
		{"application/octet-stream", "a.html", "", false},
		{"application/octet-stream", "a.svg", "", false},
		{"application/octet-stream", "noext", "", false},
	}
	for _, c := range cases {
		got, ok := previewType(c.stored, c.key)
		if got != c.want || ok != c.ok {
			t.Errorf("%q %q: got %q %v", c.stored, c.key, got, ok)
		}
	}
}

func TestAttachmentDisposition(t *testing.T) {
	d := attachmentDisposition(`dir/we"ird\name é.html`)
	if !strings.HasPrefix(d, "attachment; ") || strings.Count(d, `"`) != 2 || strings.ContainsAny(strings.SplitN(d, "filename*", 2)[0], "\r\n\\") {
		t.Fatalf("%s", d)
	}
	if !strings.Contains(d, "filename*=UTF-8''") || strings.Contains(d, "dir/") {
		t.Fatalf("%s", d)
	}
	if got := attachmentDisposition("folder/"); !strings.Contains(got, `filename="download"`) {
		t.Fatalf("%s", got)
	}
}
