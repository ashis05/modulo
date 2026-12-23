package garage

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ashis05/modulo/agent/internal/secrets"
	"github.com/ashis05/modulo/contracts"
)

const testToken = "tok-super-secret-admin-token"

func newStub(t *testing.T, h http.HandlerFunc) *Client {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	c, err := NewClient(srv.URL, secrets.NewSecret(testToken), nil)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestNewClientValidates(t *testing.T) {
	for _, base := range []string{"", "garage:3903", "ftp://garage:3903", "http://u:p@garage:3903", "http://"} {
		if _, err := NewClient(base, secrets.NewSecret("x"), nil); err == nil {
			t.Errorf("%q accepted", base)
		}
	}
	if _, err := NewClient("http://garage:3903", secrets.NewSecret(""), nil); err == nil {
		t.Error("an empty token was accepted")
	}
}

func TestRequestShape(t *testing.T) {
	var gotAuth, gotPath, gotMethod, gotCT string
	var gotBody bytes.Buffer
	c := newStub(t, func(w http.ResponseWriter, r *http.Request) {
		gotAuth, gotPath, gotMethod, gotCT = r.Header.Get("Authorization"), r.URL.RequestURI(), r.Method, r.Header.Get("Content-Type")
		_, _ = gotBody.ReadFrom(r.Body)
		_, _ = w.Write([]byte(`{"id":"b1","globalAliases":["x"],"quotas":{"maxSize":null,"maxObjects":null}}`))
	})
	ctx := context.Background()
	if _, err := c.CreateBucket(ctx, "x-1234abcd"); err != nil {
		t.Fatal(err)
	}
	if gotAuth != "Bearer "+testToken || gotPath != "/v2/CreateBucket" || gotMethod != "POST" || gotCT != "application/json" || gotBody.String() != `{"globalAlias":"x-1234abcd"}` {
		t.Fatalf("auth=%q path=%q method=%s ct=%q body=%s", gotAuth, gotPath, gotMethod, gotCT, gotBody.String())
	}
	if _, err := c.GetKey(ctx, "GKabc", true); err != nil {
		t.Fatal(err)
	}
	if gotPath != "/v2/GetKeyInfo?id=GKabc&showSecretKey=true" || gotMethod != "GET" {
		t.Fatalf("path=%q", gotPath)
	}
	gotBody.Reset()
	one := int64(5)
	if err := c.SetQuotas(ctx, "b1", &one, nil); err != nil {
		t.Fatal(err)
	}
	if gotPath != "/v2/UpdateBucket?id=b1" || gotBody.String() != `{"quotas":{"maxObjects":null,"maxSize":5}}` {
		t.Fatalf("path=%q body=%s", gotPath, gotBody.String())
	}
}

func TestErrorMapping(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
		kind   Kind
		code   string
	}{
		{"unauthorized", 403, `{"code":"AccessDenied"}`, KindUnauthorized, contracts.CrateErrGarageUnavailable},
		{"401", 401, ``, KindUnauthorized, contracts.CrateErrGarageUnavailable},
		{"no key", 404, `{"code":"NoSuchAccessKey"}`, KindNotFound, contracts.CrateErrNotFound},
		{"key exists", 409, `{"code":"KeyAlreadyExists"}`, KindConflict, contracts.CrateErrRefused},
		{"not empty", 400, `{"code":"BucketNotEmpty"}`, KindBucketNotEmpty, contracts.CrateErrRefused},
		{"bad input", 400, `{"code":"InvalidRequest"}`, KindBadRequest, contracts.CrateErrBadRequest},
		{"layout not ready", 500, `{"code":"InternalError","message":"Internal error: Layout not ready"}`, KindUnavailable, contracts.CrateErrGarageUnavailable},
		{"502", 502, `<html>`, KindUnavailable, contracts.CrateErrGarageUnavailable},
		{"code only", 400, `{"code":"BucketAlreadyExists"}`, KindConflict, contracts.CrateErrRefused},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := newStub(t, func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			})
			err := c.DeleteKey(context.Background(), "GKx")
			var e *Error
			if !errors.As(err, &e) || e.Kind != tc.kind || e.Status != tc.status || e.Code() != tc.code {
				t.Fatalf("err = %v (%+v)", err, e)
			}
			if CodeOf(err) != tc.code {
				t.Fatalf("CodeOf = %s", CodeOf(err))
			}
		})
	}
}

func TestUnreachableAndCancelled(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	url := srv.URL
	srv.Close()
	c, _ := NewClient(url, secrets.NewSecret(testToken), nil)
	err := c.DeleteKey(context.Background(), "GKx")
	if !IsUnavailable(err) || errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
	if strings.Contains(err.Error(), url) || strings.Contains(err.Error(), testToken) {
		t.Fatalf("the error shows the address or the token: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := c.DeleteKey(ctx, "GKx"); !errors.Is(err, context.Canceled) {
		t.Fatalf("a cancelled call must unwrap to the context error: %v", err)
	}
}

func TestOversizedAnswer(t *testing.T) {
	c := newStub(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(bytes.Repeat([]byte("a"), maxBody+10))
	})
	if _, err := c.ListKeys(context.Background()); !IsKind(err, KindTooLarge) {
		t.Fatalf("err = %v", err)
	}
}

// The response body, including anything that looks like a secret, reaches neither the
// error text nor a log line built from the error.
func TestResponseBodyNeverReachesErrorsOrLogs(t *testing.T) {
	const leak = "LEAK-secretAccessKey-0123456789abcdef"
	c := newStub(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = fmt.Fprintf(w, `{"code":"InvalidRequest","message":"bad key %s","region":"garage","path":"/v2/ImportKey"}`, leak)
	})
	var logs bytes.Buffer
	log := slog.New(slog.NewJSONHandler(&logs, nil))
	err := c.ImportKey(context.Background(), "modulo-x", "GK0123456789abcdef01234567", secrets.NewSecret(leak+"-own"))
	if err == nil {
		t.Fatal("want an error")
	}
	log.Error("import failed", "err", err, "client", c, "token", secrets.NewSecret(testToken))
	log.Error("wrapped", "err", fmt.Errorf("step: %w", err))
	for _, s := range []string{err.Error(), logs.String(), c.String()} {
		for _, bad := range []string{leak, testToken, "InvalidRequest", "bad key"} {
			if strings.Contains(s, bad) {
				t.Fatalf("%q reaches %q", bad, s)
			}
		}
	}
}

func TestClusterStatusAndLayoutVersion(t *testing.T) {
	var applied string
	c := newStub(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v2/GetClusterStatus":
			_, _ = w.Write([]byte(`{"layoutVersion":0,"nodes":[{"id":"n1","role":null,"dataPartition":{"available":10,"total":20}}]}`))
		case "/v2/UpdateClusterLayout":
			_, _ = w.Write([]byte(`{"version":0,"roles":[]}`))
		case "/v2/ApplyClusterLayout":
			b := new(bytes.Buffer)
			_, _ = b.ReadFrom(r.Body)
			applied = b.String()
			_, _ = w.Write([]byte(`{"message":[]}`))
		}
	})
	st, err := c.ClusterStatus(context.Background())
	if err != nil || st.NodeID != "n1" || st.HasRole || st.LayoutVersion != 0 || st.DataAvailable != 10 || st.DataTotal != 20 {
		t.Fatalf("%+v %v", st, err)
	}
	if err := c.ApplySingleNodeLayout(context.Background(), "n1", 1<<30); err != nil {
		t.Fatal(err)
	}
	if applied != `{"version":1}` {
		t.Fatalf("applied %s", applied)
	}
}

func TestGetKeySecretOnlyWhenAsked(t *testing.T) {
	c := newStub(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("showSecretKey") == "true" {
			_, _ = w.Write([]byte(`{"accessKeyId":"GKa","name":"modulo-x","secretAccessKey":"abc","buckets":[{"id":"b1"}]}`))
			return
		}
		_, _ = w.Write([]byte(`{"accessKeyId":"GKa","name":"modulo-x","buckets":[]}`))
	})
	k, _ := c.GetKey(context.Background(), "GKa", false)
	if k.HasSecret {
		t.Fatal("no secret asked, none expected")
	}
	k, _ = c.GetKey(context.Background(), "GKa", true)
	if !k.HasSecret || k.Secret.Value() != "abc" || len(k.Buckets) != 1 || fmt.Sprint(k.Secret) != "[redacted]" {
		t.Fatalf("%+v", k)
	}
}

func TestFakeFollowsTheSpike(t *testing.T) {
	ctx := context.Background()
	f := NewFake()
	if _, err := f.CreateBucket(ctx, "a-1"); !IsUnavailable(err) {
		t.Fatalf("before the layout: %v", err)
	}
	st, _ := f.ClusterStatus(ctx)
	_ = f.ApplySingleNodeLayout(ctx, st.NodeID, 1)
	b, err := f.CreateBucket(ctx, "a-1")
	if err != nil {
		t.Fatal(err)
	}
	sec := secrets.NewSecret(strings.Repeat("a", 64))
	if err := f.ImportKey(ctx, "modulo-k", "GKaaaaaaaaaaaaaaaaaaaaaaaa", sec); err != nil {
		t.Fatal(err)
	}
	if err := f.ImportKey(ctx, "modulo-k", "GKaaaaaaaaaaaaaaaaaaaaaaaa", sec); !IsConflict(err) {
		t.Fatalf("a used id: %v", err)
	}
	_ = f.AllowBucketKey(ctx, b.ID, "GKaaaaaaaaaaaaaaaaaaaaaaaa", Permissions{Read: true, Write: true})
	s3, _ := f.Open("GKaaaaaaaaaaaaaaaaaaaaaaaa", sec)
	if err := s3.SetCORS(ctx, "a-1", []string{"https://p"}); !IsKind(err, KindUnauthorized) {
		t.Fatalf("CORS without owner: %v", err)
	}
	_ = f.AllowBucketKey(ctx, b.ID, "GKaaaaaaaaaaaaaaaaaaaaaaaa", Permissions{Owner: true})
	if err := s3.SetCORS(ctx, "a-1", []string{"https://p"}); err != nil {
		t.Fatal(err)
	}
	_ = f.DenyBucketKey(ctx, b.ID, "GKaaaaaaaaaaaaaaaaaaaaaaaa", Permissions{Owner: true})
	if p, _ := f.Perms("a-1", "GKaaaaaaaaaaaaaaaaaaaaaaaa"); p.Owner || !p.Read || !p.Write {
		t.Fatalf("perms %+v", p)
	}
	if err := f.DeleteKey(ctx, "GKaaaaaaaaaaaaaaaaaaaaaaaa"); err != nil {
		t.Fatal(err)
	}
	if err := f.ImportKey(ctx, "modulo-k", "GKaaaaaaaaaaaaaaaaaaaaaaaa", sec); !IsConflict(err) {
		t.Fatalf("a deleted id must stay burned: %v", err)
	}
	f.PutObject("a-1", "x", 1)
	if err := f.DeleteBucket(ctx, b.ID); !IsKind(err, KindBucketNotEmpty) {
		t.Fatalf("%v", err)
	}
	_ = time.Now
}
