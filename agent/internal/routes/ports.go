package routes

import (
	"context"
	"sort"
	"sync"
)

// Host is one custom hostname of an app. Wildcard is true for "*.example.com"
// (Mode 2); Name then holds the name without the "*." (example.com), so the
// rule builder never sees the asterisk.
type Host struct {
	Name     string
	Wildcard bool
}

// DomainRouter owns the dom-<slug>.yml files, separate
// from app-<slug>.yml so a deploy never touches domains and a domain change
// never needs a deploy. Implemented in agent/internal/routes/domains.go
// (the files are written from the domains table only).
type DomainRouter interface {
	// WriteDomains replaces the app's custom-domain route with one router for
	// all hostnames, pointing at the service app-<appSlug>@file. An empty
	// list removes the file. Hostnames are validated again here.
	WriteDomains(ctx context.Context, appSlug string, hostnames []Host) error
	// WriteDomainRoutes is WriteDomains plus, when redirectTo is not empty, a
	// permanent redirect from the app's default address to https://<redirectTo>.
	// redirectTo must be one of hostnames (a verified, non-wildcard primary).
	WriteDomainRoutes(ctx context.Context, appSlug string, hostnames []Host, redirectTo string) error
	// RemoveDomains deletes the app's dom file. A missing file is success.
	RemoveDomains(ctx context.Context, appSlug string) error
	// ListDomainFiles returns the app slugs that have a dom-<slug>.yml on disk, sorted.
	ListDomainFiles(ctx context.Context) ([]string, error)
}

// FakeDomainRouter is an in-memory DomainRouter for tests. The zero value is ready to use.
type FakeDomainRouter struct {
	mu    sync.Mutex
	Files map[string][]Host // slug to hostnames
	// Redirects holds the redirect target per slug, only when there is one.
	Redirects map[string]string
	Calls     []string
	// Err, if set, is returned by every call.
	Err error
}

var _ DomainRouter = (*FakeDomainRouter)(nil)

func (f *FakeDomainRouter) WriteDomains(ctx context.Context, slug string, hosts []Host) error {
	return f.WriteDomainRoutes(ctx, slug, hosts, "")
}

func (f *FakeDomainRouter) WriteDomainRoutes(_ context.Context, slug string, hosts []Host, redirectTo string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Calls = append(f.Calls, "WriteDomains "+slug)
	if f.Err != nil {
		return f.Err
	}
	if f.Files == nil {
		f.Files = map[string][]Host{}
	}
	if len(hosts) == 0 {
		delete(f.Files, slug)
		delete(f.Redirects, slug)
		return nil
	}
	f.Files[slug] = append([]Host(nil), hosts...)
	if f.Redirects == nil {
		f.Redirects = map[string]string{}
	}
	if redirectTo == "" {
		delete(f.Redirects, slug)
	} else {
		f.Redirects[slug] = redirectTo
	}
	return nil
}

func (f *FakeDomainRouter) RemoveDomains(_ context.Context, slug string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Calls = append(f.Calls, "RemoveDomains "+slug)
	if f.Err != nil {
		return f.Err
	}
	delete(f.Files, slug)
	delete(f.Redirects, slug)
	return nil
}

func (f *FakeDomainRouter) ListDomainFiles(_ context.Context) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Calls = append(f.Calls, "ListDomainFiles")
	if f.Err != nil {
		return nil, f.Err
	}
	out := make([]string, 0, len(f.Files))
	for s := range f.Files {
		out = append(out, s)
	}
	sort.Strings(out)
	return out, nil
}
