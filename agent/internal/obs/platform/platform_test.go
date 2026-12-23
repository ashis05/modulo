package platform

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/agent/internal/dockerx"
	"github.com/ashis05/modulo/agent/internal/obs"
)

const gb = int64(1 << 30)

type memStore struct {
	mu   sync.Mutex
	rows []db.UpsertPlatformStatsParams
}

func (m *memStore) UpsertPlatformStats(_ context.Context, a db.UpsertPlatformStatsParams) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.rows = append(m.rows, a)
	return nil
}

func (m *memStore) count() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.rows)
}

type fakeDisk struct {
	u     dockerx.DiskUsage
	err   error
	calls atomic.Int32
	block chan struct{} // when set, DiskUsage waits for it (ignoring ctx, like a stuck daemon)
	boom  bool
}

func (f *fakeDisk) DiskUsage(ctx context.Context) (dockerx.DiskUsage, error) {
	f.calls.Add(1)
	if f.boom {
		panic("boom")
	}
	if f.block != nil {
		<-f.block
	}
	return f.u, f.err
}

func host(f func(expr string) (float64, bool)) *obs.FakeMetricStore {
	return &obs.FakeMetricStore{Func: func(q obs.MetricQuery) ([]obs.MetricSeries, error) {
		v, ok := f(q.Expr)
		if !ok {
			return nil, nil
		}
		return []obs.MetricSeries{{Points: []obs.MetricPoint{{T: q.Start, V: v}}}}, nil
	}}
}

func healthyHost() *obs.FakeMetricStore {
	return host(func(e string) (float64, bool) {
		switch e {
		case qDiskTotal:
			return float64(110 * gb), true
		case qDiskFree:
			return float64(62 * gb), true
		case qMemTotal:
			return float64(16 * gb), true
		case qMemAvail:
			return float64(12 * gb), true
		case qCPU:
			return 22.5, true
		case qLoad1:
			return 0.75, true
		}
		return 0, false
	})
}

func usage() dockerx.DiskUsage {
	return dockerx.DiskUsage{
		ImagesBytes: 17 * gb, BuildCacheBytes: 10 * gb, ContainersBytes: 40 << 20,
		VolumesBytes: 10 * gb,
		VolumeBytes:  map[string]int64{BuildKitVolume: 7 * gb, "modulo-dbdata-aaaa1111": 2 * gb},
	}
}

func quiet() *slog.Logger { return slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil)) }

func sampler(d Disk, m obs.MetricStore) (*Sampler, *memStore) {
	st := &memStore{}
	return New(Options{Docker: d, Metrics: m, Store: st, Log: quiet(), Budget: 2 * time.Second}), st
}

func TestSampleAllSourcesAndNoDoubleCount(t *testing.T) {
	s, st := sampler(&fakeDisk{u: usage()}, healthyHost())
	p := s.Sample(context.Background())
	if st.count() != 1 {
		t.Fatalf("saved %d rows", st.count())
	}
	if len(p.SourceErrors) != 0 {
		t.Fatalf("errors %v", p.SourceErrors)
	}
	// Build cache is the BuildKit volume; volumes lose it; the daemon's 10 GB cache is not added.
	if p.BuildCacheBytes.Int64 != 7*gb || p.VolumesBytes.Int64 != 3*gb || p.ImagesBytes.Int64 != 17*gb {
		t.Fatalf("split: images=%d build=%d volumes=%d", p.ImagesBytes.Int64, p.BuildCacheBytes.Int64, p.VolumesBytes.Int64)
	}
	if p.BuildCacheBytes.Int64+p.VolumesBytes.Int64 != usage().VolumesBytes {
		t.Fatal("build cache + volumes must equal Docker's volumes total")
	}
	if p.DiskTotalBytes.Int64 != 110*gb || p.DiskFreeBytes.Int64 != 62*gb ||
		p.HostMemTotalBytes.Int64 != 16*gb || p.HostMemAvailBytes.Int64 != 12*gb {
		t.Fatalf("host numbers wrong: %+v", p)
	}
	f, _ := p.CpuBusyPct.Float64Value()
	l, _ := p.Load1.Float64Value()
	if f.Float64 != 22.5 || l.Float64 != 0.75 {
		t.Fatalf("cpu %v load %v", f.Float64, l.Float64)
	}
}

func TestVolumesNeverNegative(t *testing.T) {
	u := dockerx.DiskUsage{ImagesBytes: -1, VolumesBytes: 1 * gb, VolumeBytes: map[string]int64{BuildKitVolume: 5 * gb}}
	i, b, v := Split(u)
	if i != 0 || b != 5*gb || v != 0 {
		t.Fatalf("got %d %d %d", i, b, v)
	}
}

func TestDockerDownLeavesDockerColumnsNull(t *testing.T) {
	s, _ := sampler(&fakeDisk{err: errors.New("secret text from the daemon")}, healthyHost())
	p := s.Sample(context.Background())
	if p.ImagesBytes.Valid || p.BuildCacheBytes.Valid || p.VolumesBytes.Valid {
		t.Fatal("docker columns must be null")
	}
	if !p.DiskTotalBytes.Valid || !p.HostMemTotalBytes.Valid || !p.CpuBusyPct.Valid {
		t.Fatal("host columns should still be filled")
	}
	if strings.Join(p.SourceErrors, ",") != ErrDocker {
		t.Fatalf("errors %v", p.SourceErrors)
	}
}

func TestPrometheusDownLeavesHostColumnsNull(t *testing.T) {
	m := &obs.FakeMetricStore{Err: errors.New("http://prometheus:9090 refused")}
	s, _ := sampler(&fakeDisk{u: usage()}, m)
	p := s.Sample(context.Background())
	if p.DiskTotalBytes.Valid || p.DiskFreeBytes.Valid || p.HostMemTotalBytes.Valid || p.HostMemAvailBytes.Valid ||
		p.CpuBusyPct.Valid || p.Load1.Valid {
		t.Fatal("host columns must be null")
	}
	if !p.ImagesBytes.Valid || !p.VolumesBytes.Valid {
		t.Fatal("docker columns should still be filled")
	}
	want := []string{ErrCPU, ErrDisk, ErrLoad, ErrMemory}
	if strings.Join(p.SourceErrors, ",") != strings.Join(want, ",") {
		t.Fatalf("errors %v", p.SourceErrors)
	}
	for _, e := range p.SourceErrors {
		if strings.Contains(e, "prometheus") || strings.Contains(e, "http") {
			t.Fatalf("error code leaks text: %q", e)
		}
	}
}

func TestEachHostSourceFailsAlone(t *testing.T) {
	cases := map[string]string{qDiskTotal: ErrDisk, qDiskFree: ErrDisk, qMemTotal: ErrMemory, qMemAvail: ErrMemory, qCPU: ErrCPU, qLoad1: ErrLoad}
	for expr, code := range cases {
		m := host(func(e string) (float64, bool) {
			if e == expr {
				return 0, false // no series
			}
			v, ok := healthyHost().Func(obs.MetricQuery{Expr: e})
			if ok != nil || len(v) == 0 {
				return 0, false
			}
			return v[0].Points[0].V, true
		})
		s, _ := sampler(&fakeDisk{u: usage()}, m)
		p := s.Sample(context.Background())
		if len(p.SourceErrors) != 1 || p.SourceErrors[0] != code {
			t.Fatalf("%s: errors %v", expr, p.SourceErrors)
		}
		if !p.ImagesBytes.Valid {
			t.Fatalf("%s: docker should be fine", expr)
		}
	}
}

func TestPrometheusUnsetStillRecordsDocker(t *testing.T) {
	s, st := sampler(&fakeDisk{u: usage()}, nil)
	p := s.Sample(context.Background())
	if st.count() != 1 || !p.ImagesBytes.Valid || !p.BuildCacheBytes.Valid {
		t.Fatal("docker numbers must be recorded")
	}
	if p.DiskTotalBytes.Valid || p.CpuBusyPct.Valid {
		t.Fatal("host columns must be null")
	}
	if strings.Join(p.SourceErrors, ",") != ErrNoProm {
		t.Fatalf("errors %v", p.SourceErrors)
	}
}

func TestOutOfRangeHostNumbersAreNotStored(t *testing.T) {
	m := host(func(e string) (float64, bool) {
		switch e {
		case qDiskTotal:
			return float64(10 * gb), true
		case qDiskFree:
			return float64(20 * gb), true // free > total
		case qMemTotal:
			return float64(8 * gb), true
		case qMemAvail:
			return float64(1 * gb), true
		case qCPU:
			return 140, true // clamped, not rejected
		case qLoad1:
			return -1, true
		}
		return 0, false
	})
	s, _ := sampler(nil, m)
	p := s.Sample(context.Background())
	if p.DiskTotalBytes.Valid || p.DiskFreeBytes.Valid {
		t.Fatal("free larger than total must not be stored")
	}
	if p.Load1.Valid {
		t.Fatal("negative load must not be stored")
	}
	c, _ := p.CpuBusyPct.Float64Value()
	if c.Float64 != 100 {
		t.Fatalf("cpu %v", c.Float64)
	}
}

func TestDockerCallsNeverOverlapAndAreBounded(t *testing.T) {
	d := &fakeDisk{block: make(chan struct{})}
	st := &memStore{}
	s := New(Options{Docker: d, Metrics: healthyHost(), Store: st, Log: quiet(), Budget: 50 * time.Millisecond})
	start := time.Now()
	p := s.Sample(context.Background())
	if time.Since(start) > time.Second {
		t.Fatal("a stuck Docker call must not stall the sample past its budget")
	}
	if p.ImagesBytes.Valid || len(p.SourceErrors) != 1 || p.SourceErrors[0] != ErrDocker {
		t.Fatalf("got %+v", p.SourceErrors)
	}
	// The first call is still running: the next sample must not start another.
	s.Sample(context.Background())
	if n := d.calls.Load(); n != 1 {
		t.Fatalf("DiskUsage called %d times while one was in flight", n)
	}
	close(d.block)
	deadline := time.Now().Add(2 * time.Second)
	for s.dockerBusy.Load() && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	s.Sample(context.Background())
	if n := d.calls.Load(); n != 2 {
		t.Fatalf("after release DiskUsage calls = %d, want 2", n)
	}
}

func TestPanicingSourceDoesNotCrash(t *testing.T) {
	s, st := sampler(&fakeDisk{boom: true}, healthyHost())
	p := s.Sample(context.Background())
	if st.count() != 1 || p.ImagesBytes.Valid {
		t.Fatal("a panicking Docker source must give null columns and still save")
	}
	s2 := New(Options{Docker: &fakeDisk{u: usage()}, Metrics: healthyHost(), Store: &panicStore{}, Log: quiet()})
	s2.Sample(context.Background()) // must not panic
}

type panicStore struct{}

func (panicStore) UpsertPlatformStats(context.Context, db.UpsertPlatformStatsParams) error {
	panic("store")
}

func TestDaemonCacheDisagreementLoggedOnceWithoutIDs(t *testing.T) {
	var buf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&buf, nil))
	s := New(Options{Docker: &fakeDisk{u: usage()}, Metrics: healthyHost(), Store: &memStore{}, Log: log})
	s.Sample(context.Background())
	s.Sample(context.Background())
	out := buf.String()
	if n := strings.Count(out, "own build cache line differs"); n != 1 {
		t.Fatalf("logged %d times:\n%s", n, out)
	}
	if strings.Contains(out, "modulo-dbdata") || strings.Contains(out, "aaaa1111") {
		t.Fatal("the log must not carry volume names")
	}
}

func TestRunSamplesAtStartAndOnTick(t *testing.T) {
	st := &memStore{}
	s := New(Options{Docker: &fakeDisk{u: usage()}, Metrics: healthyHost(), Store: st, Log: quiet(), Interval: 20 * time.Millisecond})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { s.Run(ctx); close(done) }()
	deadline := time.Now().Add(2 * time.Second)
	for st.count() < 3 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	<-done
	if st.count() < 3 {
		t.Fatalf("only %d samples", st.count())
	}
}
