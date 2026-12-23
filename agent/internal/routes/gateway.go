package routes

// Desktop access (separable): the Traefik route of a database gateway. One file
// per database, dbg-<10 hex>.yml, in the same flat directory as the app routes.
// It is rendered only from database rows (the gateway label of the
// databases row and the container name derived from the database id), never
// from a container label and never from anything a user typed.

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/ashis05/modulo/contracts"
	"gopkg.in/yaml.v3"
)

// GatewayPort is the port the gateway container listens on.
const GatewayPort = 8080

var (
	// gatewayLabelRe is the databases.gateway_label CHECK.
	gatewayLabelRe = regexp.MustCompile(`^dbg-[0-9a-f]{10}$`)
	// gatewayContainerRe is the name the agent gives gateway containers.
	gatewayContainerRe = regexp.MustCompile(`^modulo-dbgate-[0-9a-f]{12}$`)
)

// GatewayRoute is one gateway route on disk.
type GatewayRoute struct {
	Label     string
	Container string
}

// GatewayWriter owns the dbg-<label>.yml files.
type GatewayWriter struct {
	dir    string
	suffix string
	// beforeRename is a test hook (a crash between the temp file and the rename).
	beforeRename func() error
}

// NewGatewayWriter returns a writer for dir. suffix is DBGATE_HOST_SUFFIX
// (gateway hosts are <label>.<suffix>).
func NewGatewayWriter(dir, suffix string) (*GatewayWriter, error) {
	suffix = strings.ToLower(strings.TrimSpace(suffix))
	if !domainRe.MatchString(suffix) || strings.Contains(suffix, "..") {
		return nil, fmt.Errorf("%w: bad gateway host suffix %q", ErrInvalid, suffix)
	}
	if dir == "" {
		return nil, errors.New("routes: directory is required")
	}
	return &GatewayWriter{dir: dir, suffix: suffix}, nil
}

// ValidGatewayLabel reports whether label is a gateway label (dbg- and 10 hex).
func ValidGatewayLabel(label string) bool { return gatewayLabelRe.MatchString(label) }

// ValidGatewayContainer reports whether name is a gateway container name.
func ValidGatewayContainer(name string) bool { return gatewayContainerRe.MatchString(name) }

// Host is the exact hostname of a gateway label.
func (w *GatewayWriter) Host(label string) string { return label + "." + w.suffix }

func (w *GatewayWriter) path(label string) string { return filepath.Join(w.dir, label+fileSuffix) }

// Render returns the file content, after validating both values.
func (w *GatewayWriter) Render(label, container string) ([]byte, error) {
	switch {
	case !ValidGatewayLabel(label) || !strings.HasPrefix(label, contracts.GatewaySlugPrefix):
		return nil, fmt.Errorf("%w: gateway label %q", ErrInvalid, label)
	case !ValidGatewayContainer(container):
		return nil, fmt.Errorf("%w: gateway container %q", ErrInvalid, container)
	}
	doc := map[string]any{
		"http": map[string]any{
			"routers": map[string]any{
				label: map[string]any{
					"rule":        "Host(`" + w.Host(label) + "`)",
					"entryPoints": []string{"web"},
					"service":     label,
				},
			},
			"services": map[string]any{
				label: map[string]any{
					"loadBalancer": map[string]any{
						"servers": []any{map[string]any{"url": fmt.Sprintf("http://%s:%d", container, GatewayPort)}},
					},
				},
			},
		},
	}
	body, err := yaml.Marshal(doc)
	if err != nil {
		return nil, fmt.Errorf("render gateway route: %w", err)
	}
	return append([]byte("# Written by the Modulo agent from the database. Do not edit.\n"), body...), nil
}

// Write replaces the gateway's route atomically (temp file, fsync, rename).
func (w *GatewayWriter) Write(ctx context.Context, label, container string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	body, err := w.Render(label, container)
	if err != nil {
		return err
	}
	if old, err := os.ReadFile(w.path(label)); err == nil && string(old) == string(body) {
		return nil // already right: no rewrite, so Traefik reloads nothing
	}
	final := w.path(label)
	tmp := final + ".tmp" // Traefik ignores non-.yml files
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return fmt.Errorf("write gateway route: %w", err)
	}
	cleanup := func() { _ = os.Remove(tmp) }
	if _, err := f.Write(body); err != nil {
		_ = f.Close()
		cleanup()
		return fmt.Errorf("write gateway route: %w", err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		cleanup()
		return fmt.Errorf("sync gateway route: %w", err)
	}
	if err := f.Close(); err != nil {
		cleanup()
		return fmt.Errorf("close gateway route: %w", err)
	}
	if err := os.Chmod(tmp, 0o644); err != nil {
		cleanup()
		return fmt.Errorf("chmod gateway route: %w", err)
	}
	if w.beforeRename != nil {
		if err := w.beforeRename(); err != nil {
			cleanup()
			return err
		}
	}
	if err := os.Rename(tmp, final); err != nil {
		cleanup()
		return fmt.Errorf("replace gateway route: %w", err)
	}
	syncDir(w.dir)
	return nil
}

// Delete removes the route file. A missing file is success.
func (w *GatewayWriter) Delete(ctx context.Context, label string) error {
	if !ValidGatewayLabel(label) {
		return fmt.Errorf("%w: gateway label %q", ErrInvalid, label)
	}
	err := os.Remove(w.path(label))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove gateway route: %w", err)
	}
	_ = os.Remove(w.path(label) + ".tmp")
	syncDir(w.dir)
	return nil
}

// List returns the gateway routes on disk, sorted by label. Other files are
// ignored, and so is one that is not a valid gateway route.
func (w *GatewayWriter) List(ctx context.Context) ([]GatewayRoute, error) {
	entries, err := os.ReadDir(w.dir)
	if err != nil {
		return nil, fmt.Errorf("list gateway routes: %w", err)
	}
	var out []GatewayRoute
	for _, e := range entries {
		n := e.Name()
		if e.IsDir() || !strings.HasSuffix(n, fileSuffix) {
			continue
		}
		label := strings.TrimSuffix(n, fileSuffix)
		if !ValidGatewayLabel(label) {
			continue
		}
		r := GatewayRoute{Label: label}
		if b, err := os.ReadFile(filepath.Join(w.dir, n)); err == nil {
			r.Container = parseGatewayContainer(b, label)
		}
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Label < out[j].Label })
	return out, nil
}

func parseGatewayContainer(b []byte, label string) string {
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
		return ""
	}
	svc, ok := doc.HTTP.Services[label]
	if !ok || len(svc.LoadBalancer.Servers) == 0 {
		return ""
	}
	host, _, _ := strings.Cut(strings.TrimPrefix(svc.LoadBalancer.Servers[0].URL, "http://"), ":")
	return host
}
