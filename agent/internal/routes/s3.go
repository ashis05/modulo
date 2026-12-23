package routes

// The Traefik route of the S3 endpoint, s3.<base_domain>. One file,
// s3.yml, in the same directory as the app routes. It is rendered only from
// the database (platform_settings.base_domain, and "at least one crate is ready" is the
// caller's decision), never from a container label or anything a user typed.
//
// The router answers only connections from cloudflared's network (the same ClientIP rule
// the panel router has): Traefik's web entrypoint also listens on every project network,
// and an app that sent a forged Host there must not reach Garage. Garage is on
// modulo_storage with Traefik; only its S3 port (3900) is ever routed. The Host header
// goes through unchanged, because SigV4 signs it. Traefik does not buffer request bodies.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/ashis05/modulo/contracts"
	"gopkg.in/yaml.v3"
)

const (
	// S3File is the route file's name. App routes are app-*.yml, so the names never meet.
	S3File = "s3.yml"
	// EdgeCIDR is modulo_edge, where cloudflared lives (the same value panel.yml has).
	EdgeCIDR = "172.28.0.0/16"
	// S3Upstream is Garage's S3 port on modulo_storage.
	S3Upstream = "http://garage:3900"
)

// S3Writer owns s3.yml.
type S3Writer struct {
	dir string
	// beforeRename is a test hook (a crash between the temp file and the rename).
	beforeRename func() error
}

// NewS3Writer returns a writer for dir (TRAEFIK_ROUTES_DIR).
func NewS3Writer(dir string) (*S3Writer, error) {
	if dir == "" {
		return nil, errors.New("routes: directory is required")
	}
	return &S3Writer{dir: dir}, nil
}

func (w *S3Writer) path() string { return filepath.Join(w.dir, S3File) }

// S3Host is the hostname of the S3 endpoint under baseDomain, or an error when
// baseDomain is not a plain domain name.
func S3Host(baseDomain string) (string, error) {
	d := strings.ToLower(strings.TrimSpace(baseDomain))
	if !domainRe.MatchString(d) || strings.Contains(d, "..") || len(d) > 200 {
		return "", fmt.Errorf("%w: base domain %q", ErrInvalid, baseDomain)
	}
	return contracts.CrateHostLabel + "." + d, nil
}

// Render returns the file content for baseDomain.
func (w *S3Writer) Render(baseDomain string) ([]byte, error) {
	host, err := S3Host(baseDomain)
	if err != nil {
		return nil, err
	}
	doc := map[string]any{"http": map[string]any{
		"routers": map[string]any{
			"modulo-s3": map[string]any{
				"rule":        "Host(`" + host + "`) && ClientIP(`" + EdgeCIDR + "`)",
				"entryPoints": []string{"web"},
				"middlewares": []string{"modulo-s3-headers"},
				// No access-log line for this router: Traefik logs the request path with the
				// query string, and a presigned URL's query holds X-Amz-Signature and
				// X-Amz-Credential (never log tokens). Router-level observability
				// opt-out exists since Traefik v3.3 (the stack pins v3.8.0). Nothing reads
				// the Traefik access log, so no consumer loses anything.
				"observability": map[string]any{"accessLogs": false},
				"service":       "modulo-s3",
			},
		},
		"middlewares": map[string]any{
			"modulo-s3-headers": map[string]any{
				"headers": map[string]any{
					"contentTypeNosniff": true, "frameDeny": true,
					"referrerPolicy": "no-referrer",
					"customResponseHeaders": map[string]any{
						// Anything served from this origin runs in an opaque sandbox with no
						// loads, so a stored HTML or SVG object cannot act even if opened.
						// An <img> embed on another origin is not affected by this header.
						"Content-Security-Policy": "sandbox; default-src 'none'",
						// Presigned URLs are bearer credentials: no shared or browser cache.
						"Cache-Control": "private, no-store",
					},
				},
			},
		},
		"services": map[string]any{
			"modulo-s3": map[string]any{
				"loadBalancer": map[string]any{
					"passHostHeader": true,
					"servers":        []any{map[string]any{"url": S3Upstream}},
				},
			},
		},
	}}
	body, err := yaml.Marshal(doc)
	if err != nil {
		return nil, fmt.Errorf("render s3 route: %w", err)
	}
	return append([]byte("# Written by the Modulo agent from the database. Do not edit.\n"), body...), nil
}

// Write replaces s3.yml atomically (temp file, fsync, chmod 0644 so Traefik can read
// it, rename). A byte-identical file is left alone so Traefik does not reload.
func (w *S3Writer) Write(ctx context.Context, baseDomain string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	body, err := w.Render(baseDomain)
	if err != nil {
		return err
	}
	if cur, err := os.ReadFile(w.path()); err == nil && bytes.Equal(cur, body) {
		return nil
	}
	tmp := w.path() + ".tmp" // Traefik ignores non-.yml files
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return fmt.Errorf("write s3 route: %w", err)
	}
	cleanup := func() { _ = os.Remove(tmp) }
	if _, err := f.Write(body); err != nil {
		_ = f.Close()
		cleanup()
		return fmt.Errorf("write s3 route: %w", err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		cleanup()
		return fmt.Errorf("sync s3 route: %w", err)
	}
	if err := f.Close(); err != nil {
		cleanup()
		return fmt.Errorf("close s3 route: %w", err)
	}
	if err := os.Chmod(tmp, 0o644); err != nil {
		cleanup()
		return fmt.Errorf("chmod s3 route: %w", err)
	}
	if w.beforeRename != nil {
		if err := w.beforeRename(); err != nil {
			cleanup()
			return err
		}
	}
	if err := os.Rename(tmp, w.path()); err != nil {
		cleanup()
		return fmt.Errorf("replace s3 route: %w", err)
	}
	syncDir(w.dir)
	return nil
}

// Remove deletes s3.yml. A missing file is success.
func (w *S3Writer) Remove(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	err := os.Remove(w.path())
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove s3 route: %w", err)
	}
	_ = os.Remove(w.path() + ".tmp")
	syncDir(w.dir)
	return nil
}

// Exists reports whether s3.yml is on disk.
func (w *S3Writer) Exists() bool {
	_, err := os.Stat(w.path())
	return err == nil
}
