package routes

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/ashis05/modulo/agent/internal/hostname"
	"github.com/ashis05/modulo/contracts"
	"gopkg.in/yaml.v3"
)

const (
	domPrefix = "dom-"

	// Explicit router priorities. Traefik ranks routers by
	// rule length when no priority is set, so a long custom-domain rule could
	// outrank a platform route. Platform routes (Host(`<slug>.<domain>`),
	// panel.yml) keep their length-based priority, which is above these, and
	// an exact custom name beats a wildcard one.
	priorityExact    = 10
	priorityWildcard = 5

	// The HTTP-to-HTTPS redirect routers match the same names plus a request
	// header, so they must beat the serving router of the same name: +2 each.
	// They stay far below platform routes (rule length, 20 or more) and never
	// overlap them, since no custom name lies under APP_DOMAIN. An exact
	// redirect (12) is above every wildcard router, and a wildcard redirect
	// (7) is below every exact serving router (10), so across apps the
	// exact-before-wildcard order still holds.
	priorityExactRedirect    = priorityExact + 2
	priorityWildcardRedirect = priorityWildcard + 2

	// Cloudflare sets Cf-Visitor on every request it proxies (also through
	// cloudflared) and overwrites a client-sent one. Traefik has only the
	// plain web entrypoint, so it cannot tell http from https itself, and
	// X-Forwarded-Proto is replaced for untrusted peers. A request with no
	// header, or with "https", is served as before.
	// The default-address redirect router matches the app's platform name. That
	// name is also the host of the app's own router in app-<slug>.yml, whose
	// Traefik priority is its rule length (about 40); this one is far above it
	// so the primary redirect always wins.
	priorityDefaultRedirect = 10000

	visitorHTTPRule = " && HeaderRegexp(`Cf-Visitor`, `\"scheme\":\\s*\"http\"`)"
)

// DomainWriter implements DomainRouter on a directory: one flat file
// dom-<slug>.yml per app, next to app-<slug>.yml.
type DomainWriter struct {
	dir      string
	domain   string
	template hostname.AppHostTemplate
	// beforeRename is a test hook that runs after the temp file is written and
	// before it replaces the real one (simulates a crash in between).
	beforeRename func() error
}

var _ DomainRouter = (*DomainWriter)(nil)

// NewDomains returns a DomainWriter for dir. domain is APP_DOMAIN: nothing
// equal to or under it is ever written as a custom hostname.
func NewDomains(dir, domain, template string) (*DomainWriter, error) {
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
	return &DomainWriter{dir: dir, domain: domain, template: t}, nil
}

func (w *DomainWriter) path(slug string) string {
	return filepath.Join(w.dir, domPrefix+slug+fileSuffix)
}

// rules builds the Traefik rules, one for exact names and one for wildcards.
// Every name has been through hostname.Validate again, so it holds only
// [a-z0-9.-] and cannot carry a backtick, space or operator into the YAML.
func (w *DomainWriter) rules(hosts []Host) (exact, wild string, err error) {
	var ex, wc []string
	seen := map[string]bool{}
	for _, h := range hosts {
		full := h.Name
		if h.Wildcard {
			full = "*." + h.Name
		}
		// Name never holds the "*." itself, and nothing under the platform domain is allowed.
		if strings.Contains(h.Name, "*") || hostname.Validate(full, contracts.DomainModeAccount, w.domain) != hostname.OK {
			return "", "", fmt.Errorf("%w: hostname %q", ErrInvalid, full)
		}
		if seen[full] {
			continue
		}
		seen[full] = true
		if h.Wildcard {
			wc = append(wc, "HostRegexp(`^[^.]+\\."+regexp.QuoteMeta(h.Name)+"$`)")
		} else {
			ex = append(ex, "Host(`"+h.Name+"`)")
		}
	}
	sort.Strings(ex)
	sort.Strings(wc)
	return strings.Join(ex, " || "), strings.Join(wc, " || "), nil
}

// Render returns the file content for an app's custom domains. hosts must not be empty.
func (w *DomainWriter) Render(appSlug string, hosts []Host) ([]byte, error) {
	return w.RenderRedirect(appSlug, hosts, "")
}

// RenderRedirect is Render plus, when redirectTo is not empty, a router for the
// app's default address (<slug>.<APP_DOMAIN>) that answers with a permanent
// redirect to https://<redirectTo> keeping the path and query. redirectTo must
// be an exact (non-wildcard) name that is also in hosts: the caller only passes
// a verified primary domain, and it is checked again here.
func (w *DomainWriter) RenderRedirect(appSlug string, hosts []Host, redirectTo string) ([]byte, error) {
	return w.renderRedirect(context.Background(), appSlug, hosts, redirectTo)
}

func (w *DomainWriter) renderRedirect(ctx context.Context, appSlug string, hosts []Host, redirectTo string) ([]byte, error) {
	if !ValidSlug(appSlug) {
		return nil, fmt.Errorf("%w: slug %q", ErrInvalid, appSlug)
	}
	if len(hosts) == 0 {
		return nil, fmt.Errorf("%w: no hostnames", ErrInvalid)
	}
	exact, wild, err := w.rules(hosts)
	if err != nil {
		return nil, err
	}
	service := "app-" + appSlug + "@file"
	routers := map[string]any{}
	redirect := "dom-" + appSlug + "-redir"
	if exact != "" {
		routers[redirect] = map[string]any{
			"rule": "(" + exact + ")" + visitorHTTPRule, "entryPoints": []string{"web"},
			"service": "noop@internal", "middlewares": []string{redirect}, "priority": priorityExactRedirect,
		}
		routers["dom-"+appSlug] = map[string]any{
			"rule": exact, "entryPoints": []string{"web"}, "service": service, "priority": priorityExact,
		}
	}
	if wild != "" {
		routers[redirect+"-wc"] = map[string]any{
			"rule": "(" + wild + ")" + visitorHTTPRule, "entryPoints": []string{"web"},
			"service": "noop@internal", "middlewares": []string{redirect}, "priority": priorityWildcardRedirect,
		}
		routers["dom-"+appSlug+"-wc"] = map[string]any{
			"rule": wild, "entryPoints": []string{"web"}, "service": service, "priority": priorityWildcard,
		}
	}
	middlewares := map[string]any{
		redirect: map[string]any{"redirectScheme": map[string]any{"scheme": "https", "permanent": true}},
	}
	if redirectTo != "" {
		found := false
		for _, h := range hosts {
			if !h.Wildcard && h.Name == redirectTo {
				found = true
			}
		}
		// The target is written into a replacement string, so it must be a plain
		// validated name: no "$", backtick or space can get through hostname.Validate.
		if !found || hostname.Validate(redirectTo, contracts.DomainModeAccount, w.domain) != hostname.OK {
			return nil, fmt.Errorf("%w: redirect target %q", ErrInvalid, redirectTo)
		}
		name := "dom-" + appSlug + "-primary"
		defaults := []string{"Host(`" + w.template.Host(appSlug, w.domain) + "`)"}
		routers[name] = map[string]any{
			"rule": strings.Join(defaults, " || "), "entryPoints": []string{"web"},
			"service": "noop@internal", "middlewares": []string{name}, "priority": priorityDefaultRedirect,
		}
		// redirectRegex sees the full URL (scheme://host/path?query). Traefik answers a
		// permanent redirect with 301 for GET and HEAD and 308 for every other method.
		middlewares[name] = map[string]any{"redirectRegex": map[string]any{
			"regex": `^https?://[^/]+(.*)$`, "replacement": "https://" + redirectTo + "${1}", "permanent": true,
		}}
	}
	body, err := yaml.Marshal(map[string]any{"http": map[string]any{"routers": routers, "middlewares": middlewares}})
	if err != nil {
		return nil, fmt.Errorf("render domain route: %w", err)
	}
	return append([]byte("# Written by the Modulo agent from the database. Do not edit.\n"), body...), nil
}

// WriteDomains replaces the app's custom-domain route atomically. An empty
// list removes the file.
func (w *DomainWriter) WriteDomains(ctx context.Context, appSlug string, hosts []Host) error {
	return w.WriteDomainRoutes(ctx, appSlug, hosts, "")
}

// WriteDomainRoutes is WriteDomains with the default-address redirect (see
// RenderRedirect). redirectTo is empty for no redirect.
func (w *DomainWriter) WriteDomainRoutes(ctx context.Context, appSlug string, hosts []Host, redirectTo string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(hosts) == 0 {
		return w.RemoveDomains(ctx, appSlug)
	}
	body, err := w.renderRedirect(ctx, appSlug, hosts, redirectTo)
	if err != nil {
		return err
	}
	final := w.path(appSlug)
	tmp := final + ".tmp" // Traefik ignores non-.yml files
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return fmt.Errorf("write domain route: %w", err)
	}
	cleanup := func() { _ = os.Remove(tmp) }
	if _, err := f.Write(body); err != nil {
		_ = f.Close()
		cleanup()
		return fmt.Errorf("write domain route: %w", err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		cleanup()
		return fmt.Errorf("sync domain route: %w", err)
	}
	if err := f.Close(); err != nil {
		cleanup()
		return fmt.Errorf("close domain route: %w", err)
	}
	if err := os.Chmod(tmp, 0o644); err != nil {
		cleanup()
		return fmt.Errorf("chmod domain route: %w", err)
	}
	if w.beforeRename != nil {
		if err := w.beforeRename(); err != nil {
			cleanup()
			return err
		}
	}
	if err := os.Rename(tmp, final); err != nil {
		cleanup()
		return fmt.Errorf("replace domain route: %w", err)
	}
	syncDir(w.dir)
	return nil
}

// RemoveDomains deletes the app's dom file. A missing file is success.
func (w *DomainWriter) RemoveDomains(_ context.Context, appSlug string) error {
	if !ValidSlug(appSlug) {
		return fmt.Errorf("%w: slug %q", ErrInvalid, appSlug)
	}
	err := os.Remove(w.path(appSlug))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove domain route: %w", err)
	}
	_ = os.Remove(w.path(appSlug) + ".tmp")
	syncDir(w.dir)
	return nil
}

// ListDomainFiles returns the app slugs that have a dom-<slug>.yml, sorted.
func (w *DomainWriter) ListDomainFiles(_ context.Context) ([]string, error) {
	entries, err := os.ReadDir(w.dir)
	if err != nil {
		return nil, fmt.Errorf("list domain routes: %w", err)
	}
	var out []string
	for _, e := range entries {
		n := e.Name()
		if e.IsDir() || !strings.HasPrefix(n, domPrefix) || !strings.HasSuffix(n, fileSuffix) {
			continue
		}
		slug := strings.TrimSuffix(strings.TrimPrefix(n, domPrefix), fileSuffix)
		if ValidSlug(slug) {
			out = append(out, slug)
		}
	}
	sort.Strings(out)
	return out, nil
}
