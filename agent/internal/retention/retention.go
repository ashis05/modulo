// Package retention keeps the registry from filling the disk: per
// app it keeps the live image, the newest successful builds and anything
// deployed in the last 24 hours, deletes the other manifests through the
// registry API, and then garbage-collects the blobs with the registry stopped.
//
// The job is weekly (Sunday 21:30 UTC), takes a build slot (queue.slotType must
// list "prune_registry") and refuses to run while a
// deployment is queued or deploying, because the GC needs the registry down.
package retention

import (
	"context"
	"errors"
	"fmt"
	"github.com/ashis05/modulo/agent/internal/runtimenames"
	"log/slog"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/agent/internal/deps"
	"github.com/ashis05/modulo/agent/internal/dockerx"
	"github.com/ashis05/modulo/agent/internal/queue"
	"github.com/ashis05/modulo/contracts"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Defaults.
const (
	DefaultKeep           = 5
	DefaultRecent         = 24 * time.Hour
	DefaultRequeueDelay   = 5 * time.Minute
	DefaultRegistryVolume = "modulo-registry"
	gcName                = DefaultRegistryVolume + "-gc" // with the default volume; the job names it <volume>-gc
	registryConfig        = "/etc/docker/registry/config.yml"
	// composeServiceLabel finds the registry container: it is the compose
	// service named "registry".
	composeServiceLabel = "com.docker.compose.service"
)

// Store is the part of db.Queries retention uses.
type Store interface {
	CountInflightDeployments(ctx context.Context) (int64, error)
	ListAllApps(ctx context.Context) ([]db.ListAllAppsRow, error)
	ListSuccessfulBuildsForApp(ctx context.Context, appID uuid.UUID) ([]db.ListSuccessfulBuildsForAppRow, error)
	ListProtectedImageRefs(ctx context.Context, since time.Time) ([]string, error)
	MarkBuildImagePruned(ctx context.Context, id uuid.UUID) error
	CountImagesPrunedAfterLastGC(ctx context.Context) (int64, error)
	InsertDelayedJobIfNoneQueued(ctx context.Context, arg db.InsertDelayedJobIfNoneQueuedParams) (int64, error)
}

var _ Store = (*db.Queries)(nil)

// Runner is one configured retention job.
type Runner struct {
	Store          Store
	Docker         dockerx.Docker
	Registry       *Registry
	Log            *slog.Logger
	Keep           int
	Recent         time.Duration
	RequeueDelay   time.Duration
	RegistryVolume string
	// Gate makes the whole run exclusive with builds and deploys (nil: no gate).
	Gate *deps.Gate
	// UpTimeout and UpPoll bound the wait for /v2/ after the registry restarts.
	UpTimeout time.Duration
	UpPoll    time.Duration
	Now       func() time.Time
}

// NewRunner builds the production Runner. RETAIN_IMAGES (default 5) and
// REGISTRY_VOLUME (default modulo-registry) come from the environment.
func NewRunner(d deps.Deps, docker dockerx.Docker) *Runner {
	keep := DefaultKeep
	if v, err := strconv.Atoi(os.Getenv("RETAIN_IMAGES")); err == nil && v >= 1 && v <= 100 {
		keep = v
	}
	vol := runtimenames.Get().RegistryVolume // REGISTRY_VOLUME, validated by config.Load (default modulo-registry)
	return &Runner{
		Store: d.Q, Docker: docker, Log: d.Log, Keep: keep, RegistryVolume: vol, Gate: d.Gate,
		Registry: &Registry{Base: "http://" + d.Config.RegistryPushHost, User: d.Config.RegistryUser, Password: d.Config.RegistryPassword},
	}
}

// Handler returns the handler for the "prune_registry" job type.
func Handler(d deps.Deps, docker dockerx.Docker) queue.Handler {
	r := NewRunner(d, docker)
	return func(ctx context.Context, _ db.Job) error { return r.Run(ctx) }
}

func (r *Runner) defaults() {
	if r.Keep < 1 {
		r.Keep = DefaultKeep
	}
	if r.Recent <= 0 {
		r.Recent = DefaultRecent
	}
	if r.RequeueDelay <= 0 {
		r.RequeueDelay = DefaultRequeueDelay
	}
	if r.RegistryVolume == "" {
		r.RegistryVolume = DefaultRegistryVolume
	}
	if r.UpTimeout <= 0 {
		r.UpTimeout = 60 * time.Second
	}
	if r.UpPoll <= 0 {
		r.UpPoll = time.Second
	}
	if r.Now == nil {
		r.Now = time.Now
	}
	if r.Log == nil {
		r.Log = slog.Default()
	}
}

// splitRef turns registry:5000/proj/app:sha into ("proj/app", "sha").
func splitRef(ref string) (repo, tag string, ok bool) {
	i := strings.IndexByte(ref, '/')
	if i < 0 {
		return "", "", false
	}
	rest := ref[i+1:]
	j := strings.LastIndexByte(rest, ':')
	if j <= 0 || j == len(rest)-1 || strings.Contains(rest[j:], "/") {
		return "", "", false
	}
	return rest[:j], rest[j+1:], true
}

type candidate struct {
	buildID uuid.UUID
	ref     string
	repo    string
	tag     string
}

// Run is one retention pass.
func (r *Runner) Run(ctx context.Context) error {
	r.defaults()

	// Wait for running builds and deploys, and keep new ones out until done:
	// GC stops the registry, and a push or pull then would fail.
	defer r.Gate.Exclusive()()

	if deferred, err := r.deferForDeploys(ctx, "before pruning"); err != nil || deferred {
		return err
	}

	cands, keepTags, err := r.plan(ctx)
	if err != nil {
		return err
	}

	deleted, estimate, pruned, err := r.deleteManifests(ctx, cands, keepTags)
	if err != nil {
		return err
	}
	r.Log.Info("registry manifests deleted", "count", deleted, "estimated_mb_at_most", estimate>>20)

	r.removeHostImages(ctx, pruned)

	need := deleted > 0
	if !need {
		n, err := r.Store.CountImagesPrunedAfterLastGC(ctx)
		if err != nil {
			return fmt.Errorf("count images pruned since last gc: %w", err)
		}
		need = n > 0
	}
	if !need {
		r.Log.Info("registry gc skipped: nothing deleted since the last run")
		return nil
	}
	// A deploy may have started during the deletes; the GC needs the registry down.
	if deferred, err := r.deferForDeploys(ctx, "before garbage collection"); err != nil || deferred {
		return err
	}
	return r.garbageCollect(ctx)
}

// deferForDeploys re-queues the job in a few minutes when a deployment is in
// flight (exclusive with deploys). It reports whether it deferred.
func (r *Runner) deferForDeploys(ctx context.Context, when string) (bool, error) {
	n, err := r.Store.CountInflightDeployments(ctx)
	if err != nil {
		return false, fmt.Errorf("count in-flight deployments: %w", err)
	}
	if n == 0 {
		return false, nil
	}
	_, err = r.Store.InsertDelayedJobIfNoneQueued(ctx, db.InsertDelayedJobIfNoneQueuedParams{
		Type: string(contracts.JobPruneRegistry), Payload: []byte(`{}`), DelaySecs: r.RequeueDelay.Seconds(),
	})
	if err != nil && !isNoRows(err) {
		return false, fmt.Errorf("re-queue registry prune: %w", err)
	}
	r.Log.Info("registry prune deferred: deployments in flight", "in_flight", n, "retry_in", r.RequeueDelay.String(), "when", when)
	return true, nil
}

func isNoRows(err error) bool { return errors.Is(err, pgx.ErrNoRows) }

// plan decides what to delete. keepTags maps repo to the tags that must stay
// (the digests behind them are resolved later, so a digest shared with a kept
// tag is never deleted).
func (r *Runner) plan(ctx context.Context) ([]candidate, map[string]map[string]bool, error) {
	protectedRefs, err := r.Store.ListProtectedImageRefs(ctx, r.Now().Add(-r.Recent))
	if err != nil {
		return nil, nil, fmt.Errorf("list protected images: %w", err)
	}
	keepTags := map[string]map[string]bool{}
	keep := func(ref string) {
		if repo, tag, ok := splitRef(ref); ok {
			if keepTags[repo] == nil {
				keepTags[repo] = map[string]bool{}
			}
			keepTags[repo][tag] = true
		}
	}
	for _, ref := range protectedRefs {
		keep(ref)
	}

	apps, err := r.Store.ListAllApps(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("list apps: %w", err)
	}
	var cands []candidate
	for _, app := range apps {
		if app.Status != "active" { // 'deleting' apps are the delete job's business (4.17)
			continue
		}
		builds, err := r.Store.ListSuccessfulBuildsForApp(ctx, app.ID)
		if err != nil {
			return nil, nil, fmt.Errorf("list builds of %s: %w", app.Slug, err)
		}
		for i, b := range builds {
			if !b.ImageRef.Valid {
				continue
			}
			if i < r.Keep {
				keep(b.ImageRef.String)
			}
		}
		for i, b := range builds {
			if i < r.Keep || !b.ImageRef.Valid || b.ImagePrunedAt != nil {
				continue
			}
			repo, tag, ok := splitRef(b.ImageRef.String)
			if !ok {
				r.Log.Warn("skipping image with an unparsable ref", "build_id", b.ID)
				continue
			}
			cands = append(cands, candidate{buildID: b.ID, ref: b.ImageRef.String, repo: repo, tag: tag})
		}
	}
	// A protected ref (live, in flight, or deployed within 24 h) is never a candidate.
	out := cands[:0]
	for _, c := range cands {
		if !keepTags[c.repo][c.tag] {
			out = append(out, c)
		}
	}
	return out, keepTags, nil
}

// deleteManifests deletes the candidates' manifests and marks their builds
// pruned. It returns how many manifests were deleted, an upper bound on bytes,
// and the refs now gone.
func (r *Runner) deleteManifests(ctx context.Context, cands []candidate, keepTags map[string]map[string]bool) (deleted int, estimate int64, pruned []string, err error) {
	// Digests that must survive: whatever the kept tags point to.
	keepDigests := map[string]bool{}
	repos := make([]string, 0, len(keepTags))
	for repo := range keepTags {
		repos = append(repos, repo)
	}
	sort.Strings(repos)
	wanted := map[string]bool{}
	for _, c := range cands {
		wanted[c.repo] = true
	}
	for _, repo := range repos {
		if !wanted[repo] {
			continue
		}
		for tag := range keepTags[repo] {
			m, found, lerr := r.Registry.Lookup(ctx, repo, tag)
			if lerr != nil {
				return deleted, estimate, pruned, lerr
			}
			if found {
				keepDigests[repo+"@"+m.Digest] = true
			}
		}
	}

	gone := map[string]bool{}
	for _, c := range cands {
		m, found, lerr := r.Registry.Lookup(ctx, c.repo, c.tag)
		if lerr != nil {
			return deleted, estimate, pruned, lerr
		}
		key := c.repo + "@" + m.Digest
		switch {
		case !found:
			// already gone from the registry: just record it
		case keepDigests[key]:
			r.Log.Info("image shares its manifest with a kept tag, keeping the manifest", "ref", c.ref)
			continue
		case !gone[key]:
			if derr := r.Registry.DeleteManifest(ctx, c.repo, m.Digest); derr != nil {
				return deleted, estimate, pruned, derr
			}
			gone[key] = true
			deleted++
			estimate += m.Size
		}
		if merr := r.Store.MarkBuildImagePruned(ctx, c.buildID); merr != nil {
			return deleted, estimate, pruned, fmt.Errorf("mark build %s pruned: %w", c.buildID, merr)
		}
		pruned = append(pruned, c.ref)
	}
	return deleted, estimate, pruned, nil
}

// removeHostImages drops the Docker daemon's copy of each pruned image unless
// a container uses it. Failures are logged: the cache is a nicety.
func (r *Runner) removeHostImages(ctx context.Context, refs []string) {
	if len(refs) == 0 {
		return
	}
	containers, err := r.Docker.ListByLabel(ctx, map[string]string{})
	if err != nil {
		r.Log.Warn("host image cleanup skipped: cannot list containers", "err", err)
		return
	}
	used := map[string]bool{}
	for _, c := range containers {
		used[c.Image] = true
	}
	removed := 0
	for _, ref := range refs {
		if used[ref] {
			continue
		}
		if err := r.Docker.RemoveImage(ctx, ref); err != nil {
			r.Log.Warn("remove host image failed", "ref", ref, "err", err)
			continue
		}
		removed++
	}
	r.Log.Info("host images removed", "count", removed)
}

// garbageCollect stops the registry, runs `registry garbage-collect` in a
// one-off container of the same image on the same volume, and starts the
// registry again. The restart is deferred, so a failed GC cannot leave it down.
func (r *Runner) garbageCollect(ctx context.Context) (err error) {
	reg, err := r.findRegistry(ctx)
	if err != nil {
		return err
	}
	if err := r.Docker.StopContainer(ctx, reg.Name); err != nil {
		// It may be half-stopped; start it again rather than leave it down.
		_ = r.Docker.StartContainer(context.WithoutCancel(ctx), reg.Name)
		return fmt.Errorf("stop registry: %w", err)
	}
	defer func() {
		// Even if the job was cancelled, the registry must come back.
		sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
		defer cancel()
		if serr := r.Docker.StartContainer(sctx, reg.Name); serr != nil {
			err = errors.Join(err, fmt.Errorf("start registry again: %w", serr))
			return
		}
		if !r.waitUp(sctx) {
			err = errors.Join(err, errors.New("registry did not answer /v2/ after restart"))
		}
	}()

	code, logs, rerr := r.Docker.RunOneOff(ctx, dockerx.ContainerSpec{
		Name: r.RegistryVolume + "-gc", Image: reg.Image,
		Cmd:             []string{"garbage-collect", registryConfig},
		CapDrop:         []string{"ALL"},
		NoNewPrivileges: true,
		ReadOnly:        true,
		PidsLimit:       128,
		Memory:          256 << 20,
		NanoCPUs:        1_000_000_000,
		Network:         "none",
		Labels:          map[string]string{contracts.LabelRole: "registry-gc"},
		LogConfig:       dockerx.LogConfig{Type: "json-file", Config: map[string]string{"max-size": "1m", "max-file": "1"}},
		Mounts:          []dockerx.Mount{{Source: r.RegistryVolume, Target: "/var/lib/registry"}},
		AutoRemove:      true,
	})
	if rerr != nil {
		return fmt.Errorf("registry garbage-collect: %w", rerr)
	}
	if code != 0 {
		return fmt.Errorf("registry garbage-collect exited %d: %s", code, tail(logs, 500))
	}
	r.Log.Info("registry garbage collection finished", "output", tail(logs, 300))
	return nil
}

func (r *Runner) findRegistry(ctx context.Context) (dockerx.ContainerInfo, error) {
	list, err := r.Docker.ListByLabel(ctx, map[string]string{composeServiceLabel: "registry"})
	if err != nil {
		return dockerx.ContainerInfo{}, fmt.Errorf("find registry container: %w", err)
	}
	for _, c := range list {
		if strings.Contains(c.Image, "registry") {
			return c, nil
		}
	}
	return dockerx.ContainerInfo{}, errors.New("registry container not found (compose service label \"registry\")")
}

func (r *Runner) waitUp(ctx context.Context) bool {
	deadline := time.Now().Add(r.UpTimeout)
	for {
		if r.Registry.Up(ctx) {
			return true
		}
		if time.Now().After(deadline) || ctx.Err() != nil {
			return false
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(r.UpPoll):
		}
	}
}

func tail(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) <= n {
		return s
	}
	return "…" + s[len(s)-n:]
}

// SplitRef is splitRef for other packages (app delete).
func SplitRef(ref string) (repo, tag string, ok bool) { return splitRef(ref) }
