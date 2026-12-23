package backend

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ashis05/modulo/contracts"
)

const echoSecret = "SELECTOR-modulo-web-aaaaaaaa-and-log-text-hunter2"

func newClient(t *testing.T, h http.Handler, mut func(*Config)) (*Client, *httptest.Server) {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	cfg := Config{BaseURL: srv.URL, Timeout: 2 * time.Second, MaxBody: 1 << 10, Concurrency: 2}
	if mut != nil {
		mut(&cfg)
	}
	c, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return c, srv
}

func q() url.Values { return url.Values{"query": {echoSecret}} }

func wantCode(t *testing.T, err error, code string) {
	t.Helper()
	if err == nil || Code(err) != code {
		t.Fatalf("err %v, want code %s", err, code)
	}
	if strings.Contains(err.Error(), echoSecret) || strings.Contains(err.Error(), "127.0.0.1") || strings.Contains(err.Error(), "http") {
		t.Fatalf("error carries more than a code: %q", err.Error())
	}
}

func TestSuccessAndPost(t *testing.T) {
	c, _ := newClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		_, _ = w.Write([]byte(r.Method + ":" + r.Form.Get("query")))
	}), nil)
	for method, f := range map[string]func(context.Context, string, url.Values) ([]byte, error){"GET": c.Get, "POST": c.Post} {
		b, err := f(context.Background(), "/x", url.Values{"query": {"abc"}})
		if err != nil || string(b) != method+":abc" {
			t.Fatalf("%s: %q %v", method, b, err)
		}
	}
}

func TestServerErrorEchoingTheQueryGivesOnlyACode(t *testing.T) {
	c, _ := newClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		http.Error(w, "parse error in "+r.Form.Get("query"), http.StatusInternalServerError)
	}), nil)
	_, err := c.Post(context.Background(), "/x", q())
	wantCode(t, err, contracts.ObsErrBackendUnavailable)
}

func TestClientErrorIsBadRequestAndDoesNotOpenTheBreaker(t *testing.T) {
	c, _ := newClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, echoSecret, http.StatusBadRequest)
	}), nil)
	for i := 0; i < 10; i++ {
		_, err := c.Post(context.Background(), "/x", q())
		wantCode(t, err, contracts.ObsErrBadRequest)
	}
	if c.Open() {
		t.Fatal("4xx opened the breaker")
	}
}

func TestHugeBodyIsTooLarge(t *testing.T) {
	c, _ := newClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(strings.Repeat("x", 5000)))
	}), nil)
	_, err := c.Get(context.Background(), "/x", nil)
	wantCode(t, err, contracts.ObsErrTooLarge)
	if c.Open() {
		t.Fatal("too_large counted as an outage")
	}
	// Exactly at the cap is fine.
	c2, _ := newClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(strings.Repeat("x", 1<<10)))
	}), nil)
	if b, err := c2.Get(context.Background(), "/x", nil); err != nil || len(b) != 1<<10 {
		t.Fatalf("%d %v", len(b), err)
	}
}

func TestSlowHeadersAndSlowBodyTimeOut(t *testing.T) {
	c, _ := newClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(300 * time.Millisecond)
	}), func(c *Config) { c.Timeout = 80 * time.Millisecond })
	start := time.Now()
	_, err := c.Get(context.Background(), "/x", nil)
	wantCode(t, err, contracts.ObsErrBackendUnavailable)
	if time.Since(start) > 250*time.Millisecond {
		t.Fatalf("took %v", time.Since(start))
	}
	// A body that trickles.
	c, _ = newClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(200)
		fl := w.(http.Flusher)
		for i := 0; i < 20; i++ {
			_, _ = w.Write([]byte("x"))
			fl.Flush()
			time.Sleep(30 * time.Millisecond)
		}
	}), func(c *Config) { c.Timeout = 100 * time.Millisecond })
	_, err = c.Get(context.Background(), "/x", nil)
	wantCode(t, err, contracts.ObsErrBackendUnavailable)
}

func TestCallerCancelIsNotABackendFailure(t *testing.T) {
	c, _ := newClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(500 * time.Millisecond)
	}), nil)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	_, err := c.Get(ctx, "/x", nil)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("%v", err)
	}
	if c.breaker.fails != 0 {
		t.Fatal("a caller's cancel counted as a failure")
	}
}

func TestRedirectIsNotFollowed(t *testing.T) {
	var hits atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits.Add(1) }))
	defer other.Close()
	c, _ := newClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL, http.StatusFound)
	}), nil)
	_, err := c.Get(context.Background(), "/x", nil)
	wantCode(t, err, contracts.ObsErrBadRequest)
	if hits.Load() != 0 {
		t.Fatal("the redirect was followed")
	}
}

func TestProxyFromEnvironmentIsIgnored(t *testing.T) {
	var hits atomic.Int32
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits.Add(1) }))
	defer proxy.Close()
	t.Setenv("HTTP_PROXY", proxy.URL)
	t.Setenv("http_proxy", proxy.URL)
	t.Setenv("NO_PROXY", "")
	c, _ := newClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("ok")) }), nil)
	if _, err := c.Get(context.Background(), "/x", nil); err != nil {
		t.Fatal(err)
	}
	if hits.Load() != 0 {
		t.Fatal("went through the environment's proxy")
	}
	// Go exempts loopback from proxies, so also pin the transport itself.
	if tr, ok := c.hc.Transport.(*http.Transport); !ok || tr.Proxy != nil {
		t.Fatal("transport may use a proxy")
	}
}

func TestBaseURLIsValidated(t *testing.T) {
	for _, u := range []string{"", "https://loki:3100", "http://user:pw@loki:3100", "http://loki:3100/path", "http://loki:3100?x=1", "ftp://loki", "loki:3100", "http://"} {
		if _, err := New(Config{BaseURL: u}); err == nil {
			t.Errorf("accepted %q", u)
		}
	}
	if _, err := New(Config{BaseURL: "http://loki:3100"}); err != nil {
		t.Fatal(err)
	}
	if _, err := New(Config{BaseURL: "http://loki:3100/"}); err != nil {
		t.Fatal(err)
	}
}

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

func TestBreakerOpensAndHalfOpens(t *testing.T) {
	var fail atomic.Bool
	fail.Store(true)
	var hits atomic.Int32
	clk := &clock{t: time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)}
	c, _ := newClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if fail.Load() {
			http.Error(w, "boom", 500)
			return
		}
		_, _ = w.Write([]byte("ok"))
	}), func(c *Config) { c.Now = clk.now })
	ctx := context.Background()
	for i := 0; i < 3; i++ {
		_, err := c.Get(ctx, "/x", nil)
		wantCode(t, err, contracts.ObsErrBackendUnavailable)
	}
	if !c.Open() || hits.Load() != 3 {
		t.Fatalf("open=%v hits=%d", c.Open(), hits.Load())
	}
	// Open: answered at once, without touching the backend.
	_, err := c.Get(ctx, "/x", nil)
	wantCode(t, err, contracts.ObsErrBackendUnavailable)
	if hits.Load() != 3 {
		t.Fatal("an open breaker called the backend")
	}
	// After 30 s: one probe. It fails, so the breaker opens again for 30 s.
	clk.add(31 * time.Second)
	if _, err := c.Get(ctx, "/x", nil); err == nil || hits.Load() != 4 {
		t.Fatalf("probe: %v hits=%d", err, hits.Load())
	}
	if _, err := c.Get(ctx, "/x", nil); err == nil || hits.Load() != 4 {
		t.Fatalf("reopened breaker called the backend: hits=%d", hits.Load())
	}
	// Next probe succeeds and closes it.
	clk.add(31 * time.Second)
	fail.Store(false)
	if b, err := c.Get(ctx, "/x", nil); err != nil || string(b) != "ok" {
		t.Fatalf("%q %v", b, err)
	}
	if c.Open() {
		t.Fatal("still open after a good probe")
	}
	if _, err := c.Get(ctx, "/x", nil); err != nil {
		t.Fatal(err)
	}
}

func TestSuccessResetsTheFailureCount(t *testing.T) {
	var n atomic.Int32
	c, _ := newClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if n.Add(1)%3 != 0 { // fail, fail, ok, fail, fail, ok ...
			http.Error(w, "x", 500)
			return
		}
		_, _ = w.Write([]byte("ok"))
	}), nil)
	for i := 0; i < 12; i++ {
		_, _ = c.Get(context.Background(), "/x", nil)
	}
	if c.Open() {
		t.Fatal("non-consecutive failures opened the breaker")
	}
}

func TestOnlyOneProbeInHalfOpen(t *testing.T) {
	clk := &clock{t: time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)}
	release := make(chan struct{})
	var hits atomic.Int32
	c, _ := newClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hits.Add(1) > 3 {
			<-release
			_, _ = w.Write([]byte("ok"))
			return
		}
		http.Error(w, "x", 500)
	}), func(c *Config) { c.Now = clk.now; c.Concurrency = 4 })
	for i := 0; i < 3; i++ {
		_, _ = c.Get(context.Background(), "/x", nil)
	}
	clk.add(31 * time.Second)
	done := make(chan error, 1)
	go func() { _, err := c.Get(context.Background(), "/x", nil); done <- err }()
	for hits.Load() < 4 {
		time.Sleep(5 * time.Millisecond)
	}
	// While the probe is in flight, a second call is refused at once.
	if _, err := c.Get(context.Background(), "/x", nil); Code(err) != contracts.ObsErrBackendUnavailable || hits.Load() != 4 {
		t.Fatalf("second call during the probe: %v hits=%d", err, hits.Load())
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestLimiterWaitsThenTimesOutBusy(t *testing.T) {
	block := make(chan struct{})
	var inflight, peak atomic.Int32
	c, _ := newClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := inflight.Add(1)
		for {
			p := peak.Load()
			if n <= p || peak.CompareAndSwap(p, n) {
				break
			}
		}
		<-block
		inflight.Add(-1)
		_, _ = w.Write([]byte("ok"))
	}), func(c *Config) {
		c.Concurrency = 2
		c.AcquireWait = 100 * time.Millisecond
		c.Timeout = 3 * time.Second
	})
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = c.Get(context.Background(), "/x", nil)
		}()
	}
	for inflight.Load() < 2 {
		time.Sleep(5 * time.Millisecond)
	}
	start := time.Now()
	_, err := c.Get(context.Background(), "/x", nil)
	wantCode(t, err, contracts.ObsErrBusy)
	if d := time.Since(start); d < 90*time.Millisecond || d > 600*time.Millisecond {
		t.Fatalf("waited %v", d)
	}
	if c.Open() {
		t.Fatal("busy counted as an outage")
	}
	close(block)
	wg.Wait()
	if peak.Load() > 2 {
		t.Fatalf("peak %d calls at once", peak.Load())
	}
	// A slot freed: the next call goes through.
	if _, err := c.Get(context.Background(), "/x", nil); err != nil {
		t.Fatal(err)
	}
}

func TestLimiterWaiterTakesAFreedSlot(t *testing.T) {
	release := make(chan struct{})
	var started atomic.Int32
	c, _ := newClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if started.Add(1) == 1 {
			<-release
		}
		_, _ = w.Write([]byte("ok"))
	}), func(c *Config) { c.Concurrency = 1; c.AcquireWait = 2 * time.Second })
	done := make(chan error, 1)
	go func() { _, err := c.Get(context.Background(), "/x", nil); done <- err }()
	for started.Load() < 1 {
		time.Sleep(5 * time.Millisecond)
	}
	second := make(chan error, 1)
	go func() { _, err := c.Get(context.Background(), "/x", nil); second <- err }()
	time.Sleep(50 * time.Millisecond)
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if err := <-second; err != nil {
		t.Fatalf("waiter: %v", err)
	}
}

type fakeConn struct {
	calls     atomic.Int32
	err       error
	container string
	network   string
}

func (f *fakeConn) ConnectNetwork(_ context.Context, c, n string) error {
	f.calls.Add(1)
	f.container, f.network = c, n
	return f.err
}

func TestReconnectOnceOnConnectFailure(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("ok")) }))
	good := srv.URL
	srv.Close() // now a refused connection
	conn := &fakeConn{}
	// After "attaching", the backend answers (we swap the address the dialer uses by
	// starting a new server on the same port is not portable; instead assert the retry happened).
	c, err := New(Config{BaseURL: good, Timeout: time.Second, Reconnect: SelfAttach(conn, "agent-ctr", "monitoring_monitoring")})
	if err != nil {
		t.Fatal(err)
	}
	_, err = c.Get(context.Background(), "/x", nil)
	wantCode(t, err, contracts.ObsErrBackendUnavailable)
	if conn.calls.Load() != 1 || conn.container != "agent-ctr" || conn.network != "monitoring_monitoring" {
		t.Fatalf("reconnect calls=%d %q %q", conn.calls.Load(), conn.container, conn.network)
	}
}

func TestReconnectNotTriedForHTTPFailures(t *testing.T) {
	conn := &fakeConn{}
	c, _ := newClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Error(w, "x", 500) }),
		func(c *Config) { c.Reconnect = SelfAttach(conn, "agent-ctr", "n") })
	_, _ = c.Get(context.Background(), "/x", nil)
	if conn.calls.Load() != 0 {
		t.Fatal("reconnected on a 500")
	}
}

func TestReconnectThenSuccess(t *testing.T) {
	// A client whose first connection fails and whose retry works: the transport
	// fails the first dial, and the reconnect "fixes" it.
	var ok atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("hello")) }))
	defer srv.Close()
	c, err := New(Config{
		BaseURL: srv.URL, Timeout: time.Second,
		Reconnect: func(context.Context) error { ok.Store(true); return nil },
		RoundTripper: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if !ok.Load() {
				return nil, dialErr()
			}
			return http.DefaultTransport.RoundTrip(r)
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	b, err := c.Get(context.Background(), "/x", nil)
	if err != nil || string(b) != "hello" {
		t.Fatalf("%q %v", b, err)
	}
}

func TestSelfContainerDefaultsToHostname(t *testing.T) {
	conn := &fakeConn{}
	if err := SelfAttach(conn, "", "net")(context.Background()); err != nil || conn.container == "" {
		t.Fatalf("%v %q", err, conn.container)
	}
}
