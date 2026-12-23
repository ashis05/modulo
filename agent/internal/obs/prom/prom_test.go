package prom

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ashis05/modulo/agent/internal/obs"
	"github.com/ashis05/modulo/agent/internal/obs/backend"
	"github.com/ashis05/modulo/contracts"
)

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

func mq() obs.MetricQuery {
	return obs.MetricQuery{Expr: `sum by (name) (container_memory_working_set_bytes{job="cadvisor",name=~"modulo-web-aaaaaaaa"})`,
		Start: t0, End: t0.Add(5 * time.Minute), Step: time.Minute}
}

func TestQueryRangeParsesGapsAndNaN(t *testing.T) {
	var form map[string][]string
	var path string
	c := newClient(t, func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		form, path = r.PostForm, r.URL.Path
		start := float64(t0.Unix())
		_, _ = fmt.Fprintf(w, `{"status":"success","data":{"resultType":"matrix","result":[
			{"metric":{"name":"modulo-web-bbbbbbbb"},"values":[[%v,"3"]]},
			{"metric":{"name":"modulo-web-aaaaaaaa"},"values":[[%v,"1.5"],[%v,"NaN"],[%v,"+Inf"],[%v,"2"]]}]}}`,
			start, start, start+60, start+120, start+180.5)
	}, Options{})
	series, err := c.QueryRange(context.Background(), mq())
	if err != nil {
		t.Fatal(err)
	}
	if path != "/api/v1/query_range" || form["step"][0] != "60" || form["start"][0] != fmt.Sprintf("%d.000", t0.Unix()) || len(form) != 4 {
		t.Fatalf("%s %v", path, form)
	}
	if len(series) != 2 || series[0].Labels["name"] != "modulo-web-aaaaaaaa" {
		t.Fatalf("%+v", series)
	}
	pts := series[0].Points
	if len(pts) != 2 || pts[0].V != 1.5 || !pts[0].T.Equal(t0) || pts[1].V != 2 || !pts[1].T.Equal(t0.Add(180*time.Second+500*time.Millisecond)) {
		t.Fatalf("%+v", pts)
	}
}

func TestQueryInstant(t *testing.T) {
	var form map[string][]string
	c := newClient(t, func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		form = r.PostForm
		_, _ = fmt.Fprintf(w, `{"status":"success","data":{"resultType":"vector","result":[{"metric":{"name":"modulo-web-aaaaaaaa"},"value":[%d,"536870912"]}]}}`, t0.Unix())
	}, Options{})
	s, err := c.Query(context.Background(), `max by (name) (container_spec_memory_limit_bytes{job="cadvisor",name=~"modulo-web-aaaaaaaa"} > 0)`, t0)
	if err != nil || len(s) != 1 || s[0].Points[0].V != 536870912 || !s[0].Points[0].T.Equal(t0) {
		t.Fatalf("%+v %v", s, err)
	}
	if form["time"][0] != fmt.Sprintf("%d.000", t0.Unix()) || len(form) != 2 {
		t.Fatalf("%v", form)
	}
	// An empty vector is simply no series.
	c = newClient(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprint(w, `{"status":"success","data":{"resultType":"vector","result":[]}}`)
	}, Options{})
	if s, err := c.Query(context.Background(), "up", t0); err != nil || len(s) != 0 {
		t.Fatalf("%+v %v", s, err)
	}
}

func TestBadInputNeverReachesTheServer(t *testing.T) {
	hits := 0
	c := newClient(t, func(w http.ResponseWriter, r *http.Request) { hits++ }, Options{})
	bad := []obs.MetricQuery{
		{Expr: "", Start: t0, End: t0.Add(time.Hour), Step: time.Minute},
		{Expr: "up", Start: t0, End: t0, Step: time.Minute},
		{Expr: "up", Start: t0, End: t0.Add(time.Hour), Step: 0},
		{Expr: "up", Start: t0, End: t0.Add(time.Hour), Step: time.Millisecond},
		{Expr: "up", Start: t0, End: t0.Add(1000 * time.Hour), Step: time.Second}, // over 11000 points
		{Expr: strings.Repeat("x", 9000), Start: t0, End: t0.Add(time.Hour), Step: time.Minute},
	}
	for i, q := range bad {
		if _, err := c.QueryRange(context.Background(), q); backend.Code(err) != contracts.ObsErrBadRequest {
			t.Errorf("%d: %v", i, err)
		}
	}
	if _, err := c.Query(context.Background(), "", t0); err == nil {
		t.Error("empty instant expression accepted")
	}
	if hits != 0 {
		t.Fatalf("%d calls", hits)
	}
}

func TestFixedErrors(t *testing.T) {
	cases := map[string]struct {
		h    http.HandlerFunc
		code string
	}{
		"500 echoing": {func(w http.ResponseWriter, r *http.Request) {
			_ = r.ParseForm()
			http.Error(w, "err: "+r.PostForm.Get("query"), 500)
		}, contracts.ObsErrBackendUnavailable},
		"422 echoing": {func(w http.ResponseWriter, r *http.Request) {
			_ = r.ParseForm()
			http.Error(w, `{"status":"error","error":"`+r.PostForm.Get("query")+`"}`, 422)
		}, contracts.ObsErrBadRequest},
		"malformed": {func(w http.ResponseWriter, r *http.Request) { _, _ = fmt.Fprint(w, `{"status":`) }, contracts.ObsErrBackendUnavailable},
		"status err": {func(w http.ResponseWriter, r *http.Request) {
			_, _ = fmt.Fprint(w, `{"status":"error","error":"container_memory"}`)
		}, contracts.ObsErrBackendUnavailable},
		"bad value": {func(w http.ResponseWriter, r *http.Request) {
			_, _ = fmt.Fprint(w, `{"status":"success","data":{"resultType":"matrix","result":[{"metric":{},"values":[[1,"abc"]]}]}}`)
		}, contracts.ObsErrBackendUnavailable},
		"bad pair": {func(w http.ResponseWriter, r *http.Request) {
			_, _ = fmt.Fprint(w, `{"status":"success","data":{"resultType":"matrix","result":[{"metric":{},"values":[[1]]}]}}`)
		}, contracts.ObsErrBackendUnavailable},
		"wrong type": {func(w http.ResponseWriter, r *http.Request) {
			_, _ = fmt.Fprint(w, `{"status":"success","data":{"resultType":"vector","result":[]}}`)
		}, contracts.ObsErrBackendUnavailable},
		"huge":     {func(w http.ResponseWriter, r *http.Request) { _, _ = fmt.Fprint(w, strings.Repeat("a", 9000)) }, contracts.ObsErrTooLarge},
		"redirect": {func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "http://127.0.0.1:1/", 307) }, contracts.ObsErrBadRequest},
	}
	for name, c := range cases {
		cl := newClient(t, c.h, Options{MaxBody: 8192})
		_, err := cl.QueryRange(context.Background(), mq())
		if err == nil || backend.Code(err) != c.code {
			t.Errorf("%s: %v want %s", name, err, c.code)
			continue
		}
		for _, bad := range []string{"container_memory", "modulo-web", "cadvisor", "127.0.0.1", "http"} {
			if strings.Contains(err.Error(), bad) {
				t.Errorf("%s: error %q contains %q", name, err.Error(), bad)
			}
		}
	}
}

func TestTimeoutAndBreaker(t *testing.T) {
	var hits atomic.Int32
	c := newClient(t, func(w http.ResponseWriter, r *http.Request) { hits.Add(1); time.Sleep(200 * time.Millisecond) }, Options{Timeout: 50 * time.Millisecond})
	for i := 0; i < 5; i++ {
		if _, err := c.QueryRange(context.Background(), mq()); backend.Code(err) != contracts.ObsErrBackendUnavailable {
			t.Fatalf("%v", err)
		}
	}
	if hits.Load() != 3 {
		t.Fatalf("%d calls reached the backend, want 3", hits.Load())
	}
}

func TestLimitsAreFour(t *testing.T) {
	if Concurrency != 4 || Timeout != 10*time.Second || MaxBody != 4<<20 {
		t.Fatal("production limits changed")
	}
}

func TestReady(t *testing.T) {
	c := newClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/-/ready" {
			t.Errorf("path %s", r.URL.Path)
		}
		_, _ = fmt.Fprint(w, "Prometheus Server is Ready.")
	}, Options{})
	if err := c.Ready(context.Background()); err != nil {
		t.Fatal(err)
	}
}
