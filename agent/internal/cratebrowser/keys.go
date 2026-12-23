package cratebrowser

import (
	"net/url"
	"path"
	"strings"
	"unicode/utf8"

	"github.com/ashis05/modulo/contracts"
)

// validKey reports whether k is an acceptable object key or folder prefix: valid UTF-8,
// at most 1024 bytes, no control characters (C0, DEL, C1) and no leading "/". An empty
// string is only valid when allowEmpty is set (the root folder). ".." is plain bytes.
func validKey(k string, allowEmpty bool) bool {
	if k == "" {
		return allowEmpty
	}
	if len(k) > contracts.CrateMaxKeyBytes || !utf8.ValidString(k) || strings.HasPrefix(k, "/") {
		return false
	}
	for _, r := range k {
		if r <= 0x1f || (r >= 0x7f && r <= 0x9f) {
			return false
		}
	}
	return true
}

// validFolderName is the new folder's own name in mkdir: no slash, at most 255 bytes.
func validFolderName(n string) bool {
	return n != "" && len(n) <= 255 && !strings.Contains(n, "/") && validKey(n, false)
}

// validContentType only labels an object: printable ASCII, at most 255 bytes.
func validContentType(t string) bool {
	if t == "" || len(t) > 255 {
		return false
	}
	for _, r := range t {
		if r < ' ' || r > '~' {
			return false
		}
	}
	return true
}

// previewType decides whether an object may be shown inline. It returns the content type
// to force with response-content-type (always one from the allowlist) and true, or false
// when the object is only ever served as an attachment. The stored type is used when it
// is on the list; an unlabelled object (octet-stream) falls back to its file extension,
// so what is sent is still an allowlisted type and never what the uploader claimed.
// html, svg and xml are never on the list.
func previewType(stored, key string) (string, bool) {
	t := strings.ToLower(strings.TrimSpace(stored))
	if i := strings.IndexByte(t, ';'); i >= 0 {
		t = strings.TrimSpace(t[:i])
	}
	if t == "" || t == "application/octet-stream" || t == "binary/octet-stream" {
		t = byExtension[strings.ToLower(path.Ext(key))]
	}
	for _, ok := range contracts.CratePreviewTypes {
		// The web app previews images, text and JSON only: the S3 router sends
		// X-Frame-Options: DENY, so a PDF cannot be framed and is download-only.
		if t == ok && t != "application/pdf" {
			if t == "text/plain" {
				return "text/plain; charset=utf-8", true
			}
			return t, true
		}
	}
	return "", false
}

var byExtension = map[string]string{
	".png": "image/png", ".jpg": "image/jpeg", ".jpeg": "image/jpeg", ".gif": "image/gif",
	".webp": "image/webp", ".avif": "image/avif", ".txt": "text/plain", ".log": "text/plain",
	".json": "application/json",
}

// attachmentDisposition is the Content-Disposition a download forces: always an
// attachment, with an ASCII fallback name and the real one as filename*.
func attachmentDisposition(key string) string {
	name := key
	if i := strings.LastIndexByte(name, '/'); i >= 0 {
		name = name[i+1:]
	}
	if name == "" {
		name = "download"
	}
	var b strings.Builder
	for _, r := range name {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '.' || r == '-' || r == '_' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	return `attachment; filename="` + b.String() + `"; filename*=UTF-8''` + url.PathEscape(name)
}
