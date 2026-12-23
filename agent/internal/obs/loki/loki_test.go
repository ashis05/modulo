package loki

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ashis05/modulo/agent/internal/obs"
	"github.com/ashis05/modulo/agent/internal/obs/backend"
	"github.com/ashis05/modulo/contracts"
)

const sel = `{job="docker",host="testhost",container=~"modulo-web-aaaaaaaa|modulo-web-bbbbbbbb"}`

var t0 = time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)

func newClient(t *testing.T, h http.HandlerFunc, o Options) *Client {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	c, err := New(srv.URL, o)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func stream(container string, vals ...[2]string) string {
	var vs []string
	for _, v := range vals {
		vs = append(vs, fmt.Sprintf("[%q,%q]", v[0], v[1]))
	}
	return fmt.Sprintf(`{"stream":{"container":%q,"job":"docker","host":"testhost"},"values":[%s]}`, container, strings.Join(vs, ","))
}

func ok(streams ...string) string {
	return `{"status":"success","data":{"resultType":"streams","result":[` + strings.Join(streams, ",") + `]}}`
}

func ns(d time.Duration) string { return strconv.FormatInt(t0.Add(d).UnixNano(), 10) }

func q(limit int) obs.LogQuery {
	return obs.LogQuery{Selector: sel, Start: t0, End: t0.Add(time.Hour), Limit: limit, Backward: true}
}

func TestQuerySendsAFixedShapeAndParses(t *testing.T) {
	var got url.Values
	var path, method string
	c := newClient(t, func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		got, path, method = r.PostForm, r.URL.Path, r.Method
		_, _ = fmt.Fprint(w, ok(
			stream("modulo-web-aaaaaaaa", [2]string{ns(2 * time.Second), "two"}, [2]string{ns(time.Second), "one"}),
			stream("modulo-web-bbbbbbbb", [2]string{ns(3 * time.Second), "three"}),
		))
	}, Options{})
	lines, err := c.Query(context.Background(), q(100))
	if err != nil {
		t.Fatal(err)
	}
	if method != "POST" || path != "/loki/api/v1/query_range" || got.Get("query") != sel || got.Get("limit") != "100" || got.Get("direction") != "backward" ||
		got.Get("start") != ns(0) || got.Get("end") != ns(time.Hour) {
		t.Fatalf("%s %s %v", method, path, got)
	}
	if len(got) != 5 {
		t.Fatalf("unexpected parameters: %v", got)
	}
	if len(lines) != 3 || lines[0].Text != "three" || lines[0].Container != "modulo-web-bbbbbbbb" || lines[2].Text != "one" || !lines[2].TS.Equal(t0.Add(time.Second)) {
		t.Fatalf("%+v", lines)
	}
	// Forward direction sorts oldest first.
	fwd := q(100)
	fwd.Backward = false
	lines, _ = c.Query(context.Background(), fwd)
	if got.Get("direction") != "forward" || lines[0].Text != "one" {
		t.Fatalf("%v %+v", got.Get("direction"), lines)
	}
}

func TestQueryRefusesSelectorsItDidNotBuild(t *testing.T) {
	var hits int
	c := newClient(t, func(w http.ResponseWriter, r *http.Request) { hits++ }, Options{})
	for _, s := range []string{
		``, `{job="docker"}`, `{container=~".+"}`,
		`{job="docker",host="testhost",container=~"modulo-web-aaaaaaaa"} |= "x"`,
		`{job="docker",host="testhost",container=~"modulo-web-aaaaaaaa|.*"}`,
	} {
		qq := q(10)
		qq.Selector = s
		if _, err := c.Query(context.Background(), qq); backend.Code(err) != contracts.ObsErrBadRequest {
			t.Errorf("%q: %v", s, err)
		}
	}
	for _, lim := range []int{0, -1, 5001} {
		if _, err := c.Query(context.Background(), q(lim)); backend.Code(err) != contracts.ObsErrBadRequest {
			t.Errorf("limit %d: %v", lim, err)
		}
	}
	bad := q(10)
	bad.End = bad.Start
	if _, err := c.Query(context.Background(), bad); err == nil {
		t.Error("empty range accepted")
	}
	if hits != 0 {
		t.Fatalf("%d calls reached the server", hits)
	}
}

func TestEndIsExclusiveAndStartInclusive(t *testing.T) {
	// A Loki that ignores the bounds: the client keeps the half-open interval anyway.
	c := newClient(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprint(w, ok(stream("modulo-web-aaaaaaaa",
			[2]string{ns(time.Hour), "at end"},
			[2]string{ns(time.Hour - 1), "just before end"},
			[2]string{ns(0), "at start"},
			[2]string{ns(-1), "before start"},
		)))
	}, Options{})
	lines, err := c.Query(context.Background(), q(10))
	if err != nil || len(lines) != 2 || lines[0].Text != "just before end" || lines[1].Text != "at start" {
		t.Fatalf("%+v %v", lines, err)
	}
}

func TestLimitIsHonouredAndThirdValueElementIgnored(t *testing.T) {
	c := newClient(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprint(w, `{"status":"success","data":{"resultType":"streams","result":[{"stream":{"container":"modulo-web-aaaaaaaa"},"values":[
			["`+ns(3*time.Second)+`","c",{"structured":"x"}],["`+ns(2*time.Second)+`","b",{}],["`+ns(time.Second)+`","a",{}]]}]}}`)
	}, Options{})
	lines, err := c.Query(context.Background(), q(2))
	if err != nil || len(lines) != 2 || lines[0].Text != "c" {
		t.Fatalf("%+v %v", lines, err)
	}
}

func TestFixedErrorsNeverCarryTheBodyOrTheQuery(t *testing.T) {
	cases := map[string]struct {
		h    http.HandlerFunc
		code string
	}{
		"500 echoing the query": {func(w http.ResponseWriter, r *http.Request) {
			_ = r.ParseForm()
			http.Error(w, "bad query "+r.PostForm.Get("query"), 500)
		}, contracts.ObsErrBackendUnavailable},
		"400 echoing the query": {func(w http.ResponseWriter, r *http.Request) {
			_ = r.ParseForm()
			http.Error(w, "parse error: "+r.PostForm.Get("query")+" log text hunter2", 400)
		}, contracts.ObsErrBadRequest},
		"malformed JSON": {func(w http.ResponseWriter, r *http.Request) { _, _ = fmt.Fprint(w, `{"status":"succ`) }, contracts.ObsErrBackendUnavailable},
		"html":           {func(w http.ResponseWriter, r *http.Request) { _, _ = fmt.Fprint(w, `<html>hunter2</html>`) }, contracts.ObsErrBackendUnavailable},
		"status error": {func(w http.ResponseWriter, r *http.Request) {
			_, _ = fmt.Fprint(w, `{"status":"error","error":"hunter2"}`)
		}, contracts.ObsErrBackendUnavailable},
		"wrong result type": {func(w http.ResponseWriter, r *http.Request) {
			_, _ = fmt.Fprint(w, `{"status":"success","data":{"resultType":"matrix","result":[]}}`)
		}, contracts.ObsErrBackendUnavailable},
		"bad timestamp": {func(w http.ResponseWriter, r *http.Request) {
			_, _ = fmt.Fprint(w, ok(stream("modulo-web-aaaaaaaa", [2]string{"nope", "x"})))
		}, contracts.ObsErrBackendUnavailable},
		"short value": {func(w http.ResponseWriter, r *http.Request) {
			_, _ = fmt.Fprint(w, `{"status":"success","data":{"resultType":"streams","result":[{"stream":{},"values":[["1"]]}]}}`)
		}, contracts.ObsErrBackendUnavailable},
		"redirect":  {func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "http://127.0.0.1:1/x", 302) }, contracts.ObsErrBadRequest},
		"huge body": {func(w http.ResponseWriter, r *http.Request) { _, _ = fmt.Fprint(w, strings.Repeat("hunter2", 2000)) }, contracts.ObsErrTooLarge},
	}
	for name, c := range cases {
		cl := newClient(t, c.h, Options{MaxBody: 4096})
		_, err := cl.Query(context.Background(), q(10))
		if err == nil || backend.Code(err) != c.code {
			t.Errorf("%s: %v want %s", name, err, c.code)
			continue
		}
		for _, bad := range []string{"hunter2", "modulo-web", "job=", "127.0.0.1", "http"} {
			if strings.Contains(err.Error(), bad) {
				t.Errorf("%s: error %q contains %q", name, err.Error(), bad)
			}
		}
	}
}

func TestTimeoutAndSlowBody(t *testing.T) {
	c := newClient(t, func(w http.ResponseWriter, r *http.Request) { time.Sleep(300 * time.Millisecond) }, Options{Timeout: 80 * time.Millisecond})
	if _, err := c.Query(context.Background(), q(10)); backend.Code(err) != contracts.ObsErrBackendUnavailable {
		t.Fatalf("%v", err)
	}
}

func TestBreakerOpensAfterThreeFailures(t *testing.T) {
	var mu sync.Mutex
	hits := 0
	clk := t0
	c := newClient(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hits++
		mu.Unlock()
		http.Error(w, "x", 500)
	}, Options{Now: func() time.Time { mu.Lock(); defer mu.Unlock(); return clk }})
	for i := 0; i < 6; i++ {
		if _, err := c.Query(context.Background(), q(10)); backend.Code(err) != contracts.ObsErrBackendUnavailable {
			t.Fatalf("%v", err)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if hits != 3 {
		t.Fatalf("%d calls reached the backend, want 3 (then the breaker answers)", hits)
	}
}

func TestConcurrencyIsTwo(t *testing.T) {
	var mu sync.Mutex
	var cur, peak int
	release := make(chan struct{})
	c := newClient(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		cur++
		if cur > peak {
			peak = cur
		}
		mu.Unlock()
		<-release
		mu.Lock()
		cur--
		mu.Unlock()
		_, _ = fmt.Fprint(w, ok())
	}, Options{AcquireWait: 2 * time.Second, Timeout: 5 * time.Second})
	var wg sync.WaitGroup
	for i := 0; i < 5; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); _, _ = c.Query(context.Background(), q(10)) }()
	}
	time.Sleep(200 * time.Millisecond)
	close(release)
	wg.Wait()
	if peak != Concurrency || Concurrency != 2 {
		t.Fatalf("peak %d, want %d (2)", peak, Concurrency)
	}
}

func TestReady(t *testing.T) {
	c := newClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/ready" {
			t.Errorf("path %s", r.URL.Path)
		}
		_, _ = fmt.Fprint(w, "ready")
	}, Options{})
	if err := c.Ready(context.Background()); err != nil {
		t.Fatal(err)
	}
	c = newClient(t, func(w http.ResponseWriter, r *http.Request) { http.Error(w, "Ingester not ready", 503) }, Options{})
	if err := c.Ready(context.Background()); backend.Code(err) != contracts.ObsErrBackendUnavailable {
		t.Fatalf("%v", err)
	}
}

func TestNewRefusesBadURL(t *testing.T) {
	for _, u := range []string{"", "https://loki:3100", "http://u:p@loki:3100", "http://loki:3100/x"} {
		if _, err := New(u, Options{}); err == nil {
			t.Errorf("accepted %q", u)
		}
	}
}

func TestCancelledCallerIsNotACodeError(t *testing.T) {
	c := newClient(t, func(w http.ResponseWriter, r *http.Request) { time.Sleep(time.Second) }, Options{})
	ctx, cancel := context.WithCancel(context.Background())
	go func() { time.Sleep(30 * time.Millisecond); cancel() }()
	_, err := c.Query(ctx, q(10))
	if err == nil || ctx.Err() == nil {
		t.Fatalf("%v", err)
	}
}
