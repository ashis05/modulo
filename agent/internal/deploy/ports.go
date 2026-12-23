// Package deploy runs deployments. This file is only the seams to other
// packages: Notifier (implemented for GitHub by ghnotify) and Router (implemented
// for Traefik route files by routes). Both have fakes or defaults here, so the
// deploy code can be tested on its own.
package deploy

import (
	"context"
	"sort"
	"sync"

	"github.com/ashis05/modulo/agent/internal/db"
)

// Deployment is the joined row a deploy job works from.
type Deployment = db.GetDeploymentWithAppRow

// Notifier tells the outside world (GitHub: the modulo/<app> status and a
// Deployment with the live URL) how a deployment is going. Calls are best
// effort: the deploy job logs a returned error and carries on, so a GitHub
// outage never fails or blocks a deploy.
type Notifier interface {
	// Deploying: the deployment started. url is https://<app>.<APP_DOMAIN>.
	Deploying(ctx context.Context, d Deployment, url string) error
	// Live: the new container took over the route.
	Live(ctx context.Context, d Deployment, url string) error
	// Failed: the deployment failed (the old version, if any, keeps serving).
	Failed(ctx context.Context, d Deployment, url string, reason string) error
	// Superseded: a newer deployment took over. d is the OLD deployment.
	Superseded(ctx context.Context, d Deployment, url string) error
}

// NopNotifier is the default until the GitHub one is wired in.
type NopNotifier struct{}

func (NopNotifier) Deploying(context.Context, Deployment, string) error      { return nil }
func (NopNotifier) Live(context.Context, Deployment, string) error           { return nil }
func (NopNotifier) Failed(context.Context, Deployment, string, string) error { return nil }
func (NopNotifier) Superseded(context.Context, Deployment, string) error     { return nil }

// Route is one app's route: <AppSlug>.<APP_DOMAIN> to ContainerName:Port.
type Route struct {
	AppSlug       string
	ContainerName string
	Port          int
}

// Router owns the Traefik route files (routes come only from the
// database; the agent writes the files from the apps and deployments tables).
// Write replaces the app's route atomically (write a temp file, rename it), so
// Traefik never sees a half-written file, and it is the cutover. Implemented by
// agent/internal/routes.
type Router interface {
	Write(ctx context.Context, appSlug, containerName string, port int) error
	// Remove deletes the app's route. A missing route is success.
	Remove(ctx context.Context, appSlug string) error
	// List returns the routes currently on disk, sorted by AppSlug.
	List(ctx context.Context) ([]Route, error)
}

// FakeRouter is an in-memory Router for tests.
type FakeRouter struct {
	mu     sync.Mutex
	Routes map[string]Route
	// Calls is the ordered log: "Write app container:port", "Remove app".
	Calls []string
	// Err, if set, is returned by Write.
	Err error
}

func (f *FakeRouter) Write(_ context.Context, appSlug, containerName string, port int) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Calls = append(f.Calls, "Write "+appSlug+" "+containerName)
	if f.Err != nil {
		return f.Err
	}
	if f.Routes == nil {
		f.Routes = map[string]Route{}
	}
	f.Routes[appSlug] = Route{AppSlug: appSlug, ContainerName: containerName, Port: port}
	return nil
}

func (f *FakeRouter) Remove(_ context.Context, appSlug string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Calls = append(f.Calls, "Remove "+appSlug)
	delete(f.Routes, appSlug)
	return nil
}

func (f *FakeRouter) List(context.Context) ([]Route, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]Route, 0, len(f.Routes))
	for _, r := range f.Routes {
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].AppSlug < out[j].AppSlug })
	return out, nil
}

var (
	_ Notifier = NopNotifier{}
	_ Router   = (*FakeRouter)(nil)
)
