// Package platform samples host and Docker numbers into platform_stats every
// five minutes. The platform overview screen reads that one
// row. A source that fails leaves its columns null and adds a fixed code to
// source_errors; nothing here ever logs a response body, an expression or a URL.
//
// Disk accounting: Docker's volumes total already contains the
// modulo-buildkit volume, which is Modulo's real build cache. The sampler stores
// that volume as build_cache_bytes and takes it out of volumes_bytes, and it
// never adds the daemon's own "Build Cache" line (a different, unused cache).
// Database volumes stay inside volumes_bytes; the panel splits them out.
package platform

import (
	"context"
	"errors"
	"github.com/ashis05/modulo/agent/internal/runtimenames"
	"log/slog"
	"math"
	"sort"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/agent/internal/deps"
	"github.com/ashis05/modulo/agent/internal/dockerx"
	"github.com/ashis05/modulo/agent/internal/obs"
	"github.com/ashis05/modulo/agent/internal/obs/backend"
	"github.com/ashis05/modulo/agent/internal/obs/prom"
	"github.com/jackc/pgx/v5/pgtype"
)

const (
	// Interval is the gap between samples.
	Interval = 5 * time.Minute
	// Budget is how long one sample may take, Docker and Prometheus together.
	Budget = 10 * time.Second
	// BuildKitVolume is the compose volume BuildKit keeps its cache in.
	BuildKitVolume = "modulo-buildkit"
)

// Fixed codes in platform_stats.source_errors.
const (
	ErrDocker    = "docker_unavailable"
	ErrDisk      = "disk_unavailable"
	ErrMemory    = "memory_unavailable"
	ErrCPU       = "cpu_unavailable"
	ErrLoad      = "load_unavailable"
	ErrNoProm    = "prometheus_not_configured"
	ErrDockerOff = "docker_not_configured"
)

// Host-side expressions. They are constants: no user text reaches Prometheus.
const (
	qDiskTotal = `max(node_filesystem_size_bytes{mountpoint="/",fstype!~"tmpfs|ramfs|overlay"})`
	qDiskFree  = `max(node_filesystem_avail_bytes{mountpoint="/",fstype!~"tmpfs|ramfs|overlay"})`
	qMemTotal  = `max(node_memory_MemTotal_bytes)`
	qMemAvail  = `max(node_memory_MemAvailable_bytes)`
	qCPU       = `100 * (1 - avg(rate(node_cpu_seconds_total{mode="idle"}[5m])))`
	qLoad1     = `max(node_load1)`
)

// Disk is the part of Docker the sampler uses.
type Disk interface {
	DiskUsage(ctx context.Context) (dockerx.DiskUsage, error)
}

// Store writes the sample.
type Store interface {
	UpsertPlatformStats(ctx context.Context, arg db.UpsertPlatformStatsParams) error
}

// Options are the hooks for tests. Zero values are production.
type Options struct {
	Docker  Disk            // nil: the Docker columns stay null (docker_not_configured)
	Metrics obs.MetricStore // nil: the host columns stay null (prometheus_not_configured)
	Store   Store
	Log     *slog.Logger
	// Interval and Budget override the defaults (tests).
	Interval time.Duration
	Budget   time.Duration
	Now      func() time.Time
}

// Sampler takes one sample at a time.
type Sampler struct {
	o Options
	// dockerBusy is set while a DiskUsage call is running, even one the sampler
	// gave up waiting for, so two calls never overlap.
	dockerBusy atomic.Bool
	warnOnce   sync.Once
}

// New builds a sampler.
func New(o Options) *Sampler {
	if o.Interval <= 0 {
		o.Interval = Interval
	}
	if o.Budget <= 0 {
		o.Budget = Budget
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Log == nil {
		o.Log = slog.Default()
	}
	return &Sampler{o: o}
}

// Start runs the sampler until ctx ends. It builds the real sources from the
// agent's deps and never blocks or crashes the agent loop. With no
// PROMETHEUS_URL it still records the Docker numbers.
func Start(ctx context.Context, d deps.Deps) {
	if d.Q == nil {
		return
	}
	o := Options{Store: d.Q, Log: d.Log}
	if d.Docker != nil {
		o.Docker = d.Docker
	}
	if d.Config.PrometheusURL != "" {
		c, err := prom.New(d.Config.PrometheusURL, prom.Options{Reconnect: reconnectFor(d)})
		if err != nil {
			d.Log.Warn("platform sampler: prometheus client not built") // no URL in the log
		} else {
			o.Metrics = c
		}
	}
	New(o).Run(ctx)
}

// reconnectFor is how the sampler rejoins the monitoring network: as the
// container OBS_SELF_CONTAINER names (empty: this container's own id), the same
// as the history and metrics handlers.
func reconnectFor(d deps.Deps) func(context.Context) error {
	if d.Docker == nil {
		return nil
	}
	return backend.SelfAttach(d.Docker, d.Config.ObsSelfContainer, d.Config.MonitoringNetwork)
}

// Run samples at start and then every Interval until ctx ends.
func (s *Sampler) Run(ctx context.Context) {
	s.Sample(ctx)
	t := time.NewTicker(s.o.Interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			s.Sample(ctx)
		}
	}
}

// Sample takes and stores one sample and returns what it stored (for tests). A
// panic in any source is caught: the sampler must not take the agent down.
func (s *Sampler) Sample(ctx context.Context) (p db.UpsertPlatformStatsParams) {
	defer func() {
		if r := recover(); r != nil {
			s.o.Log.Error("platform sampler panicked", "panic", r)
		}
	}()
	sctx, cancel := context.WithTimeout(ctx, s.o.Budget)
	defer cancel()

	var (
		wg   sync.WaitGroup
		mu   sync.Mutex
		errs []string
	)
	fail := func(code string) {
		mu.Lock()
		errs = append(errs, code)
		mu.Unlock()
	}
	// Docker and Prometheus run side by side inside the one budget. They write
	// different fields of p.
	wg.Add(1)
	go func() {
		defer wg.Done()
		defer func() {
			if recover() != nil {
				fail(ErrDocker)
			}
		}()
		s.docker(sctx, &p, fail)
	}()
	func() {
		defer func() {
			if recover() != nil {
				fail(ErrDisk)
			}
		}()
		s.host(sctx, &p, fail)
	}()
	wg.Wait()

	p.SourceErrors = sortedUnique(errs)
	if err := s.o.Store.UpsertPlatformStats(ctx, p); err != nil && ctx.Err() == nil {
		s.o.Log.Error("platform sampler: save failed", "err", err)
	}
	return p
}

type dockerResult struct {
	u   dockerx.DiskUsage
	err error
}

func (s *Sampler) docker(ctx context.Context, p *db.UpsertPlatformStatsParams, fail func(string)) {
	if s.o.Docker == nil {
		fail(ErrDockerOff)
		return
	}
	if !s.dockerBusy.CompareAndSwap(false, true) {
		fail(ErrDocker) // the last call is still running: never two at once
		return
	}
	ch := make(chan dockerResult, 1)
	go func() {
		defer s.dockerBusy.Store(false)
		defer func() {
			if recover() != nil {
				ch <- dockerResult{err: errors.New("panic")}
			}
		}()
		u, err := s.o.Docker.DiskUsage(ctx)
		ch <- dockerResult{u: u, err: err}
	}()
	select {
	case r := <-ch:
		if r.err != nil {
			fail(ErrDocker)
			return
		}
		images, build, volumes := Split(r.u)
		p.ImagesBytes, p.BuildCacheBytes, p.VolumesBytes = i8(images), i8(build), i8(volumes)
		if dc := r.u.BuildCacheBytes; dc > 0 && build > 0 && dc != build {
			s.warnOnce.Do(func() {
				s.o.Log.Info("platform sampler: the daemon's own build cache line differs from the buildkit volume; the volume is used")
			})
		}
	case <-ctx.Done():
		fail(ErrDocker)
	}
}

// Split turns Docker's disk usage into images, build cache and volumes without
// counting anything twice: the modulo-buildkit volume is the build cache and is
// taken out of the volumes total; the daemon's own cache line is ignored.
// Negative numbers (Docker uses -1 for "unknown") count as 0, and volumes never
// goes below 0.
func Split(u dockerx.DiskUsage) (images, build, volumes int64) {
	images = nonNeg(u.ImagesBytes)
	build = nonNeg(u.VolumeBytes[runtimenames.Get().BuildKitVolume])
	volumes = nonNeg(u.VolumesBytes) - build
	if volumes < 0 {
		volumes = 0
	}
	return images, build, volumes
}

func (s *Sampler) host(ctx context.Context, p *db.UpsertPlatformStatsParams, fail func(string)) {
	if s.o.Metrics == nil {
		fail(ErrNoProm)
		return
	}
	now := s.o.Now()
	one := func(expr, code string) (float64, bool) {
		series, err := s.o.Metrics.Query(ctx, expr, now)
		if err != nil || len(series) == 0 || len(series[0].Points) == 0 {
			fail(code)
			return 0, false
		}
		v := series[0].Points[0].V
		if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
			fail(code)
			return 0, false
		}
		return v, true
	}
	pair := func(qa, qb, code string) (a, b float64, ok bool) {
		a, ok1 := one(qa, code)
		b, ok2 := one(qb, code)
		if !ok1 || !ok2 {
			return 0, 0, false
		}
		if b > a { // available or free larger than the total cannot be right
			fail(code)
			return 0, 0, false
		}
		return a, b, true
	}
	if t, f, ok := pair(qDiskTotal, qDiskFree, ErrDisk); ok {
		p.DiskTotalBytes, p.DiskFreeBytes = i8(int64(t)), i8(int64(f))
	}
	if t, a, ok := pair(qMemTotal, qMemAvail, ErrMemory); ok {
		p.HostMemTotalBytes, p.HostMemAvailBytes = i8(int64(t)), i8(int64(a))
	}
	if v, ok := one(qCPU, ErrCPU); ok {
		p.CpuBusyPct = num(math.Min(v, 100))
	}
	if v, ok := one(qLoad1, ErrLoad); ok {
		p.Load1 = num(v)
	}
}

func nonNeg(v int64) int64 {
	if v < 0 {
		return 0
	}
	return v
}

func i8(v int64) pgtype.Int8 { return pgtype.Int8{Int64: v, Valid: true} }

func num(v float64) pgtype.Numeric {
	var n pgtype.Numeric
	if err := n.Scan(strconv.FormatFloat(v, 'f', 2, 64)); err != nil {
		return pgtype.Numeric{}
	}
	return n
}

func sortedUnique(in []string) []string {
	seen := map[string]bool{}
	out := []string{}
	for _, s := range in {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	sort.Strings(out)
	return out
}
