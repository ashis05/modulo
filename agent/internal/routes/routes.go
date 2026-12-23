// Package routes writes the Traefik route files. One file per app,
// <dir>/app-<slug>.yml, built from validated values only: the hostname is
// APP_HOST_TEMPLATE rendered for the slug (default <slug>-app.<APP_DOMAIN>),
// never anything a user typed. The directory is one flat volume Traefik watches; panel.yml lives there
// too and is never touched.
package routes

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/ashis05/modulo/agent/internal/deploy"
	"github.com/ashis05/modulo/agent/internal/hostname"
	"github.com/ashis05/modulo/contracts"
	"gopkg.in/yaml.v3"
)

const (
	filePrefix = "app-"
	fileSuffix = ".yml"
)

var (
	// slugRe is the same pattern as apps.slug in the database.
	slugRe = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?$`)
	// containerRe is the name the deploy job gives app containers: modulo-<slug>-<id>
	// (APP_CONTAINER_PREFIX).
	containerRe = regexp.MustCompile(`^modulo-[a-z0-9-]+-[a-f0-9]+$`)
	domainRe    = regexp.MustCompile(`^[a-z0-9]([a-z0-9.-]*[a-z0-9])?$`)
	reserved    = map[string]bool{"modulo": true, "edge": true, "www": true, "api": true, "s3": true}
)

// ErrInvalid is returned for a slug, container name or port that fails validation.
var ErrInvalid = errors.New("invalid route")

// Writer implements deploy.Router on a directory.
type Writer struct {
	dir      string
	domain   string
	template hostname.AppHostTemplate
	// beforeRename is a test hook that runs after the temp file is written and
	// before it replaces the real one (simulates a crash in between).
	beforeRename func() error
}

var _ deploy.Router = (*Writer)(nil)

// New returns a Writer for dir. domain is APP_DOMAIN (the zone) and template is
// APP_HOST_TEMPLATE (apps live at the template rendered for the slug).
func New(dir, domain, template string) (*Writer, error) {
	domain = strings.ToLower(strings.TrimSpace(domain))
	if !domainRe.MatchString(domain) || strings.Contains(domain, "..") {
		return nil, fmt.Errorf("%w: bad domain %q", ErrInvalid, domain)
	}
	if dir == "" {
		return nil, errors.New("routes: directory is required")
	}
	t, err := hostname.ParseAppHostTemplate(template)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	return &Writer{dir: dir, domain: domain, template: t}, nil
}

// ValidSlug reports whether slug is allowed in a route.
func ValidSlug(slug string) bool {
	return len(slug) <= 40 && slugRe.MatchString(slug) && !strings.Contains(slug, "--") && !reserved[slug] &&
		!strings.HasPrefix(slug, contracts.GatewaySlugPrefix) // dbg-<hex> is a database gateway host
}

func (w *Writer) path(slug string) string { return filepath.Join(w.dir, filePrefix+slug+fileSuffix) }

// Render returns the file content for a route, after validating it.
func (w *Writer) Render(slug, container string, port int) ([]byte, error) {
	switch {
	case !ValidSlug(slug):
		return nil, fmt.Errorf("%w: slug %q", ErrInvalid, slug)
	case !containerRe.MatchString(container) || len(container) > 128:
		return nil, fmt.Errorf("%w: container name %q", ErrInvalid, container)
	case port < 1 || port > 65535:
		return nil, fmt.Errorf("%w: port %d", ErrInvalid, port)
	}
	name := "app-" + slug
	host := w.template.Host(slug, w.domain)
	routers := map[string]any{
		name: map[string]any{
			"rule":        "Host(`" + host + "`)",
			"entryPoints": []string{"web"},
			"service":     name,
		},
	}
	http := map[string]any{"routers": routers}
	http["services"] = map[string]any{
		name: map[string]any{
			"loadBalancer": map[string]any{
				"servers": []any{map[string]any{"url": fmt.Sprintf("http://%s:%d", container, port)}},
			},
		},
	}
	doc := map[string]any{"http": http}
	body, err := yaml.Marshal(doc)
	if err != nil {
		return nil, fmt.Errorf("render route: %w", err)
	}
	return append([]byte("# Written by the Modulo agent from the database. Do not edit.\n"), body...), nil
}

// Write replaces the app's route atomically: temp file, fsync, chmod 0644,
// rename. The rename is the cutover.
func (w *Writer) Write(ctx context.Context, appSlug, containerName string, port int) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	body, err := w.Render(appSlug, containerName, port)
	if err != nil {
		return err
	}
	final := w.path(appSlug)
	// Byte-identical: leave the file alone, so the hourly reconcile does not
	// touch it and Traefik does not reload for nothing.
	if cur, err := os.ReadFile(final); err == nil && bytes.Equal(cur, body) {
		return nil
	}
	tmp := final + ".tmp" // Traefik ignores non-.yml files
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return fmt.Errorf("write route: %w", err)
	}
	cleanup := func() { _ = os.Remove(tmp) }
	if _, err := f.Write(body); err != nil {
		_ = f.Close()
		cleanup()
		return fmt.Errorf("write route: %w", err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		cleanup()
		return fmt.Errorf("sync route: %w", err)
	}
	if err := f.Close(); err != nil {
		cleanup()
		return fmt.Errorf("close route: %w", err)
	}
	if err := os.Chmod(tmp, 0o644); err != nil {
		cleanup()
		return fmt.Errorf("chmod route: %w", err)
	}
	if w.beforeRename != nil {
		if err := w.beforeRename(); err != nil {
			cleanup()
			return err
		}
	}
	if err := os.Rename(tmp, final); err != nil {
		cleanup()
		return fmt.Errorf("replace route: %w", err)
	}
	syncDir(w.dir)
	return nil
}

// Remove deletes the app's route file. A missing file is success.
func (w *Writer) Remove(ctx context.Context, appSlug string) error {
	if !ValidSlug(appSlug) {
		return fmt.Errorf("%w: slug %q", ErrInvalid, appSlug)
	}
	err := os.Remove(w.path(appSlug))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove route: %w", err)
	}
	_ = os.Remove(w.path(appSlug) + ".tmp")
	syncDir(w.dir)
	return nil
}

// List returns the routes on disk, sorted by slug. Files that aren't ours
// (panel.yml) are ignored, and so is a file we can't parse as a route.
func (w *Writer) List(ctx context.Context) ([]deploy.Route, error) {
	entries, err := os.ReadDir(w.dir)
	if err != nil {
		return nil, fmt.Errorf("list routes: %w", err)
	}
	var out []deploy.Route
	for _, e := range entries {
		n := e.Name()
		if e.IsDir() || !strings.HasPrefix(n, filePrefix) || !strings.HasSuffix(n, fileSuffix) {
			continue
		}
		slug := strings.TrimSuffix(strings.TrimPrefix(n, filePrefix), fileSuffix)
		if !ValidSlug(slug) {
			continue
		}
		r := deploy.Route{AppSlug: slug}
		if b, err := os.ReadFile(filepath.Join(w.dir, n)); err == nil {
			r.ContainerName, r.Port = parseTarget(b, slug)
		}
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].AppSlug < out[j].AppSlug })
	return out, nil
}

// parseTarget reads the container and port back out of a route file.
func parseTarget(b []byte, slug string) (string, int) {
	var doc struct {
		HTTP struct {
			Services map[string]struct {
				LoadBalancer struct {
					Servers []struct {
						URL string `yaml:"url"`
					} `yaml:"servers"`
				} `yaml:"loadBalancer"`
			} `yaml:"services"`
		} `yaml:"http"`
	}
	if yaml.Unmarshal(b, &doc) != nil {
		return "", 0
	}
	svc, ok := doc.HTTP.Services["app-"+slug]
	if !ok || len(svc.LoadBalancer.Servers) == 0 {
		return "", 0
	}
	u := strings.TrimPrefix(svc.LoadBalancer.Servers[0].URL, "http://")
	host, portStr, ok := strings.Cut(u, ":")
	if !ok {
		return "", 0
	}
	var port int
	_, _ = fmt.Sscanf(portStr, "%d", &port)
	return host, port
}

func syncDir(dir string) {
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
}
