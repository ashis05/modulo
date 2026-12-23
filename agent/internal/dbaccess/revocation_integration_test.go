//go:build integration

package dbaccess

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/contracts"
	"github.com/google/uuid"
)

// Ordering: ending access cuts the gateway before any database work.
// The database here never answers; the grants file and the gateway are gone
// when the close gives up.
func TestGatewayIsCutBeforeAnyDatabaseWork(t *testing.T) {
	w := newWorld(t, "postgres")
	uid, l := w.login("a@example.com", "developer", "read")
	w.setup(uid, l)
	win := w.window(l, time.Hour)
	if err := w.open(uid, win); err != nil {
		t.Fatal(err)
	}
	if !w.gatewayUp() {
		t.Fatal("no gateway while the window is open")
	}
	release := make(chan struct{})
	w.s.Exec = func(ctx context.Context, row db.Database, script string) (string, error) {
		<-release // a database that holds every statement on a lock, whatever the context says
		return "", errors.New("released")
	}
	done := make(chan error, 1)
	go func() {
		done <- w.s.HandleClose(context.Background(), w.job("db_access_close", contracts.DbWindowPayload{WindowID: win.String()}, uid))
	}()
	deadline := time.Now().Add(3 * time.Second)
	for (w.gatewayUp() || w.routeUp()) && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if w.gatewayUp() || w.routeUp() {
		close(release)
		<-done
		t.Fatal("the gateway was still up while the database work hung")
	}
	close(release)
	if err := <-done; err == nil {
		t.Fatal("close reported success with a database that never answered")
	}
	w.requireDown()
}

// One login whose role cannot be changed does not keep another
// person's closed window in the grants file.
func TestBrokenLoginDoesNotKeepOthersClosedWindows(t *testing.T) {
	w := newWorld(t, "postgres")
	aUser, a := w.login("a@example.com", "developer", "read")
	bUser, b := w.login("b@example.com", "developer", "read")
	w.setup(aUser, a)
	w.setup(bUser, b)
	winA, winB := w.window(a, time.Hour), w.window(b, time.Hour)
	if err := w.open(aUser, winA); err != nil {
		t.Fatal(err)
	}
	if err := w.open(bUser, winB); err != nil {
		t.Fatal(err)
	}
	if g := w.grantsJSON(); !strings.Contains(g, "a@example.com") || !strings.Contains(g, "b@example.com") {
		t.Fatalf("grants: %s", g)
	}
	w.s.Exec = func(context.Context, db.Database, string) (string, error) {
		return "", errors.New("the database is broken")
	}
	_ = w.close(aUser, winA)
	g := w.grantsJSON()
	if strings.Contains(g, "a@example.com") || !strings.Contains(g, "b@example.com") {
		t.Fatalf("A's closed window must be gone and B's kept: %s", g)
	}
}

// A failed login's role is disabled by the next pass, not by the
// 10-minute sweep.
func TestFailedLoginIsDisabledByThePass(t *testing.T) {
	w := newWorld(t, "postgres")
	uid, l := w.login("a@example.com", "developer", "read")
	w.setup(uid, l)
	win := w.window(l, time.Hour)
	if err := w.open(uid, win); err != nil {
		t.Fatal(err)
	}
	if r := w.eng.role(l.RoleName); r == nil || !r.login {
		t.Fatal("role not enabled")
	}
	if _, err := w.pool.Exec(context.Background(), `UPDATE db_logins SET status='failed' WHERE id=$1`, l.ID); err != nil {
		t.Fatal(err)
	}
	if err := w.s.pass(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	if r := w.eng.role(l.RoleName); r == nil || r.login {
		t.Fatalf("a failed login's role stayed enabled: %+v", r)
	}
}

// With the feature unconfigured, a teardown happens only when
// something is left over; otherwise nothing is touched.
func TestUnconfiguredTearsDownOnlyLeftovers(t *testing.T) {
	w := newWorld(t, "postgres")
	ctx := context.Background()
	// Nothing left over (no logins, no window, no gateway, no route): inert.
	w.s.Cfg.DBGateImage = ""
	if err := w.s.teardown(ctx, true); err != nil {
		t.Fatal(err)
	}
	if len(w.eng.scripts) != 0 || w.gatewayUp() || w.routeUp() {
		t.Fatalf("teardown touched a database with nothing left over: %d scripts", len(w.eng.scripts))
	}
	for _, c := range w.dk.Calls {
		if strings.HasPrefix(c, "RemoveKeepVolumes") || strings.HasPrefix(c, "CreateAndStart") {
			t.Fatalf("docker call with nothing left over: %s", c)
		}
	}
	// A login whose role is disabled and has no window is not a leftover.
	w.s.Cfg.DBGateImage = "ghcr.io/x/modulo-dbgate@sha256:" + strings.Repeat("a", 64)
	uid, l := w.login("a@example.com", "developer", "read")
	w.setup(uid, l)
	w.eng.scripts = nil
	w.s.Cfg.DBGateImage = ""
	if err := w.s.teardown(ctx, true); err != nil {
		t.Fatal(err)
	}
	for _, s := range w.eng.scripts {
		if strings.Contains(s, "ALTER ROLE") || strings.Contains(s, "NOLOGIN") || strings.Contains(s, "DROP") {
			t.Fatalf("teardown changed a database with nothing enabled: %s", s)
		}
	}
	// An open window, a gateway, a route and an enabled role are leftovers.
	w.s.Cfg.DBGateImage = "ghcr.io/x/modulo-dbgate@sha256:" + strings.Repeat("a", 64)
	win := w.window(l, time.Hour)
	if err := w.open(uid, win); err != nil {
		t.Fatal(err)
	}
	if !w.gatewayUp() || !w.routeUp() {
		t.Fatal("no gateway while open")
	}
	w.s.Cfg.DBGateImage = "" // someone switches the feature off
	if err := w.s.teardown(ctx, false); err != nil {
		t.Fatal(err)
	}
	w.requireDown()
	if st, reason := w.winStatus(win); st != "closed" || reason != "admin" {
		t.Fatalf("window %s %s", st, reason)
	}
	if r := w.eng.role(l.RoleName); r == nil || r.login {
		t.Fatalf("the login role stayed enabled: %+v", r)
	}
	// Reconcile does the same when the feature is off.
	if err := w.s.teardown(ctx, true); err != nil {
		t.Fatal(err)
	}
}

// A retried open that never finished still ends the sessions of the
// window it replaced.
func TestRetriedOpenStillEndsOldSessions(t *testing.T) {
	w := newWorld(t, "postgres")
	uid, l := w.login("a@example.com", "developer", "read")
	w.setup(uid, l)
	win := w.window(l, time.Hour)
	fail := true
	inner := w.s.Exec
	w.s.Exec = func(ctx context.Context, row db.Database, script string) (string, error) {
		if fail && strings.Contains(script, "pg_terminate_backend") {
			return "", errors.New("exec failed")
		}
		return inner(ctx, row, script)
	}
	if err := w.open(uid, win); err == nil {
		t.Fatal("expected the open to fail while sessions cannot be ended")
	}
	w.eng.mu.Lock()
	w.eng.roles[l.RoleName].sessions = 2
	w.eng.mu.Unlock()
	fail = false
	if err := w.open(uid, win); err != nil {
		t.Fatal(err)
	}
	if r := w.eng.role(l.RoleName); r.sessions != 0 {
		t.Fatalf("the retry left %d old sessions", r.sessions)
	}
}

// Cleaning up leftovers reads the list of databases AFTER it has listed the
// routes, files and gateways, so a database opened since the pass began (it is
// not in the list the pass started with) keeps its route, folder and gateway.
func TestStrayCleanupRereadsTheDatabases(t *testing.T) {
	w := newWorld(t, "postgres")
	uid, l := w.login("a@example.com", "developer", "read")
	w.setup(uid, l)
	if err := w.open(uid, w.window(l, time.Hour)); err != nil {
		t.Fatal(err)
	}
	gateways, err := w.dk.ListByLabel(context.Background(), map[string]string{contracts.LabelKind: KindGateway})
	if err != nil || len(gateways) == 0 {
		t.Fatalf("no gateway to test with: %v", err)
	}
	// The pass began before this database existed: it knows none of them.
	if err := w.s.removeStray(context.Background(), map[uuid.UUID]bool{}, map[string]bool{}, gateways); err != nil {
		t.Fatal(err)
	}
	if !w.gatewayUp() || !w.routeUp() || w.grantsJSON() == "" {
		t.Fatalf("a database opened meanwhile lost its leftovers cleanup: gateway=%v route=%v", w.gatewayUp(), w.routeUp())
	}
}

// An unsupported address must not make the first, fast step of a revocation
// fail: it gets no entry in the grants file and the others are kept.
func TestCutGatewaySkipsAnUnsupportedEmail(t *testing.T) {
	w := newWorld(t, "postgres")
	uid, l := w.login("a@example.com", "developer", "read")
	w.setup(uid, l)
	win := w.window(l, time.Hour)
	if err := w.open(uid, win); err != nil {
		t.Fatal(err)
	}
	good := db.ListOpenGrantsForDatabaseRow{WindowID: win, Email: "a@example.com", ExpiresAt: time.Now().Add(time.Hour), Access: "read"}
	bad := db.ListOpenGrantsForDatabaseRow{WindowID: uuid.New(), Email: "vİctim@example.com", ExpiresAt: time.Now().Add(time.Hour), Access: "read"}
	// A file written by an older agent can hold the unsupported address's window.
	old := `{"windows":[{"window_id":"` + win.String() + `","email":"a@example.com","expires_at":"2099-01-01T00:00:00Z","access":"read"},` +
		`{"window_id":"` + bad.WindowID.String() + `","email":"v\u0130ctim@example.com","expires_at":"2099-01-01T00:00:00Z","access":"read"}]}`
	if err := os.WriteFile(filepath.Join(w.grants, w.row.GatewayLabel, grantsFile), []byte(old), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := w.s.cutGateway(context.Background(), w.row, []db.ListOpenGrantsForDatabaseRow{bad, good}); err != nil {
		t.Fatalf("cutGateway failed on an unsupported address: %v", err)
	}
	if g := w.grantsJSON(); !strings.Contains(g, win.String()) || strings.Contains(g, "ctim") {
		t.Fatalf("grants after the cut: %s", g)
	}
}

// The reaper never waits for a database a job is working on, so role loss
// on the others is still handled on the next tick.
func TestReaperSkipsABusyDatabase(t *testing.T) {
	w := newWorld(t, "postgres")
	ml := &memLocker{}
	w.s.Locker = ml
	uid, l := w.login("a@example.com", "developer", "read")
	w.setup(uid, l)
	if _, err := w.pool.Exec(context.Background(), `DELETE FROM memberships WHERE user_id=$1`, uid); err != nil {
		t.Fatal(err)
	}
	unlock, err := ml.Lock(context.Background(), "dbaccess:"+w.row.ID.String()) // a job is stuck on this database
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- w.s.pass(context.Background(), true) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		unlock()
		<-done
		t.Fatal("the pass waited for a database that a job holds")
	}
	if got, _ := w.q.GetDbLogin(context.Background(), l.ID); got.Status == "revoked" {
		t.Fatal("the login of a busy database was handled behind the job's back")
	}
	unlock()
	if err := w.s.pass(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	if got, _ := w.q.GetDbLogin(context.Background(), l.ID); got.Status != "revoked" {
		t.Fatalf("login %s after the database was free", got.Status)
	}
}

// Passes do not overlap.
func TestPassesDoNotOverlap(t *testing.T) {
	w := newWorld(t, "postgres")
	if !passRunning.TryLock() {
		t.Fatal("a pass is running already")
	}
	err := w.s.pass(context.Background(), false)
	passRunning.Unlock()
	if !errors.Is(err, errPassRunning) {
		t.Fatalf("a second pass ran alongside the first: %v", err)
	}
}

// A pass does not wait for a database that hangs, and the next pass is not
// held up behind it either.
func TestPassDoesNotWaitForAHangingDatabase(t *testing.T) {
	w := newWorld(t, "postgres")
	w.s.Locker = &memLocker{}
	uid, l := w.login("a@example.com", "developer", "read")
	w.setup(uid, l)
	if err := w.open(uid, w.window(l, time.Hour)); err != nil {
		t.Fatal(err)
	}
	old := passWait
	passWait = 300 * time.Millisecond
	defer func() { passWait = old }()
	release := make(chan struct{})
	w.s.Exec = func(ctx context.Context, row db.Database, script string) (string, error) {
		select {
		case <-release:
		case <-ctx.Done():
		}
		return "", errors.New("the database never answered")
	}
	for i := 0; i < 2; i++ {
		start := time.Now()
		_ = w.s.pass(context.Background(), true)
		if d := time.Since(start); d > 5*time.Second {
			close(release)
			t.Fatalf("pass %d took %v: it waited for the hanging database", i+1, d)
		}
	}
	close(release)
}
