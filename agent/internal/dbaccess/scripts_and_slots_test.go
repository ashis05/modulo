package dbaccess

import (
	"context"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
)

// Agent side of the non-ASCII email check: the same rule as the gateway, before lower-casing.
func TestNonASCIIEmailIsNeverWritten(t *testing.T) {
	for _, e := range []string{"victim@gmaİl.com", "vïctim@gmail.com", "a@b.com​", "a b@c.com", ""} {
		if got, ok := NormEmail(e); ok {
			t.Errorf("NormEmail(%q) = %q, want refused", e, got)
		}
		if _, err := RenderGrants([]Grant{{WindowID: "w", Email: e, ExpiresAt: time.Now().Add(time.Hour), Access: "read"}}); err == nil {
			t.Errorf("RenderGrants wrote %q", e)
		}
	}
	if got, ok := NormEmail("  Victim@Gmail.COM "); !ok || got != "victim@gmail.com" {
		t.Fatalf("plain address: %q %v", got, ok)
	}
}

// Every name in an admin script carries its schema, no
// statement resolves a name inside database app, and ending access never
// touches an object the app can lock.
func TestAdminScriptsQualifyEveryName(t *testing.T) {
	role := "ix_0123456789ab"
	drop, _ := postgresDropScript(role)
	reassign, _ := postgresReassignScript(role)
	end, _ := postgresEndAccessScript(role)
	sessions, _ := postgresSessionsScript(role)
	login, _ := PostgresLoginScript(role, goodVerifier, true)
	scripts := map[string]string{"drop": drop, "reassign": reassign, "end": end, "sessions": sessions, "login": login, "list": postgresListScript()}
	for name, s := range scripts {
		for _, bad := range []string{" pg_roles", " pg_database", " pg_stat_activity", " pg_authid", " pg_auth_members", " pg_shdepend", "(pg_terminate_backend", " count("} {
			if strings.Contains(s, bad) {
				t.Errorf("%s script uses %q without pg_catalog.", name, bad)
			}
		}
	}
	// In database app only a bare REASSIGN / DROP OWNED runs: no SELECT, no
	// function, nothing that resolves a name the app could shadow.
	for name, s := range map[string]string{"drop": drop, "reassign": reassign} {
		inApp := false
		for _, l := range strings.Split(s, "\n") {
			switch {
			case strings.HasPrefix(l, `\c app`):
				inApp = true
			case strings.HasPrefix(l, `\c postgres`):
				inApp = false
			case inApp && !strings.HasPrefix(l, "REASSIGN OWNED BY "+role+" TO :owner;") && !strings.HasPrefix(l, "DROP OWNED BY "+role+";"):
				t.Errorf("%s: %q runs in database app", name, l)
			}
		}
	}
	// Ending access touches no object of the role or the app, and ends sessions
	// before it disables the role and again after.
	if strings.Contains(end, "REASSIGN") || strings.Contains(end, `\c `) || strings.Contains(end, "DROP") {
		t.Errorf("the end-access script does cleanup: %s", end)
	}
	first, last := strings.Index(end, "pg_terminate_backend"), strings.LastIndex(end, "pg_terminate_backend")
	if first < 0 || first == last || !(first < strings.Index(end, "NOLOGIN") && strings.Index(end, "NOLOGIN") < last) {
		t.Errorf("end-access order is not terminate, NOLOGIN, terminate: %s", end)
	}
}

// memLocker is a per-key lock in memory, for the tests that need no Postgres.
type memLocker struct {
	mu sync.Mutex
	ch map[string]chan struct{}
}

func (l *memLocker) Lock(ctx context.Context, key string) (func(), error) {
	for {
		l.mu.Lock()
		if l.ch == nil {
			l.ch = map[string]chan struct{}{}
		}
		c, held := l.ch[key]
		if !held {
			c = make(chan struct{})
			l.ch[key] = c
			l.mu.Unlock()
			return func() {
				l.mu.Lock()
				delete(l.ch, key)
				l.mu.Unlock()
				close(c)
			}, nil
		}
		l.mu.Unlock()
		select {
		case <-c:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

func (l *memLocker) LockCtx(ctx context.Context, key string) (context.Context, func(), error) {
	u, err := l.Lock(ctx, key)
	return ctx, u, err
}

func (l *memLocker) TryLockCtx(ctx context.Context, key string) (context.Context, func(), bool, error) {
	l.mu.Lock()
	if l.ch == nil {
		l.ch = map[string]chan struct{}{}
	}
	if _, held := l.ch[key]; held {
		l.mu.Unlock()
		return ctx, nil, false, nil
	}
	l.mu.Unlock()
	u, err := l.Lock(ctx, key)
	return ctx, u, err == nil, err
}

// A burst of jobs runs at most MaxConcurrentJobs at once; the
// slot is taken only after the database lock, so jobs queued behind one stuck
// database take no slots and the other databases still run.
func TestSlotsAreTakenAfterTheDatabaseLock(t *testing.T) {
	s := &Service{Locker: &memLocker{}}
	var cur, peak atomic.Int32
	run := func(ctx context.Context, id uuid.UUID, hold time.Duration) error {
		ctx, unlock, err := s.lockDatabase(ctx, id)
		if err != nil {
			return err
		}
		defer unlock()
		n := cur.Add(1)
		for {
			p := peak.Load()
			if n <= p || peak.CompareAndSwap(p, n) {
				break
			}
		}
		select {
		case <-time.After(hold):
		case <-ctx.Done():
		}
		cur.Add(-1)
		return nil
	}
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); _ = run(context.Background(), uuid.New(), 20*time.Millisecond) }()
	}
	wg.Wait()
	if got := peak.Load(); got > MaxConcurrentJobs || got < 1 {
		t.Fatalf("peak concurrency %d, cap %d", got, MaxConcurrentJobs)
	}
	// One database is stuck and six more jobs queue on it: they take no slot.
	stuck := uuid.New()
	release := make(chan struct{})
	started := make(chan struct{})
	go func() {
		ctx, unlock, err := s.lockDatabase(context.Background(), stuck)
		if err != nil {
			return
		}
		defer unlock()
		_ = ctx
		close(started)
		<-release
	}()
	<-started
	wctx, wcancel := context.WithCancel(context.Background())
	for i := 0; i < 6; i++ {
		go func() { _ = run(wctx, stuck, 0) }()
	}
	time.Sleep(50 * time.Millisecond)
	if got := len(jobSlots); got != 1 {
		t.Fatalf("%d slots taken, want 1 (only the stuck holder): waiters must not hold slots", got)
	}
	// The other databases still get their slots.
	done := make(chan struct{})
	go func() {
		defer close(done)
		var w sync.WaitGroup
		for i := 0; i < 4; i++ {
			w.Add(1)
			go func() { defer w.Done(); _ = run(context.Background(), uuid.New(), 5*time.Millisecond) }()
		}
		w.Wait()
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("jobs on other databases did not run while one database was stuck")
	}
	wcancel()
	close(release)
	time.Sleep(50 * time.Millisecond)
	if got := len(jobSlots); got != 0 {
		t.Fatalf("%d slots leaked", got)
	}
}

func TestParseRoleListAcceptsOldAndNewRows(t *testing.T) {
	rs, err := parsePostgresRoles("ix_0123456789ab|t|2099-01-01T00:00:00Z|2\nix_ba9876543210|f||0|t|3\nnoise\n")
	if err != nil || len(rs) != 2 {
		t.Fatalf("%v %v", rs, err)
	}
	if rs[0].WriterKnown || rs[0].Sessions != 2 || !rs[1].WriterKnown || !rs[1].Writer || rs[1].Owns != 3 {
		t.Fatalf("%+v", rs)
	}
}

// A job that waits for a platform slot holds no database lock, so the reaper
// does not take its (healthy) database for a busy one.
func TestWaitingForASlotHoldsNoDatabaseLock(t *testing.T) {
	s := &Service{Locker: &memLocker{}}
	for i := 0; i < MaxConcurrentJobs; i++ {
		jobSlots <- struct{}{}
	}
	id := uuid.New()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, unlock, err := s.lockDatabase(ctx, id)
		if err == nil {
			unlock()
		}
	}()
	time.Sleep(100 * time.Millisecond)
	_, unlock, err := s.tryLockDatabase(context.Background(), id)
	if err != nil {
		t.Fatalf("the reaper took a database for busy only because its job waits for a slot: %v", err)
	}
	unlock()
	cancel()
	<-done
	for i := 0; i < MaxConcurrentJobs; i++ {
		<-jobSlots
	}
}
