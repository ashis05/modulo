package github

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func testKey(t *testing.T) *rsa.PrivateKey {
	t.Helper()
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func TestSignJWT(t *testing.T) {
	key := testKey(t)
	now := time.Unix(1_800_000_000, 0)
	jwt, err := SignJWT(key, 4242, now)
	if err != nil {
		t.Fatal(err)
	}
	parts := strings.Split(jwt, ".")
	if len(parts) != 3 {
		t.Fatalf("want 3 parts, got %d", len(parts))
	}
	dec := func(s string) []byte {
		b, err := base64.RawURLEncoding.DecodeString(s)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	var h map[string]string
	if err := json.Unmarshal(dec(parts[0]), &h); err != nil {
		t.Fatal(err)
	}
	if h["alg"] != "RS256" || h["typ"] != "JWT" {
		t.Fatalf("bad header %v", h)
	}
	var c struct {
		Iss string `json:"iss"`
		Iat int64  `json:"iat"`
		Exp int64  `json:"exp"`
	}
	if err := json.Unmarshal(dec(parts[1]), &c); err != nil {
		t.Fatal(err)
	}
	if c.Iss != "4242" {
		t.Fatalf("iss = %q", c.Iss)
	}
	if c.Iat != now.Unix()-60 {
		t.Fatalf("iat = %d, want 60 s in the past", c.Iat)
	}
	if c.Exp <= now.Unix() || c.Exp-c.Iat >= 600 {
		t.Fatalf("exp %d: must be ahead of now and exp-iat < 10 min", c.Exp)
	}
	sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if err := rsa.VerifyPKCS1v15(&key.PublicKey, crypto.SHA256, sum[:], dec(parts[2])); err != nil {
		t.Fatalf("signature does not verify: %v", err)
	}
}

func TestParsePrivateKey(t *testing.T) {
	key := testKey(t)
	pkcs1 := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
	der8, _ := x509.MarshalPKCS8PrivateKey(key)
	pkcs8 := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der8})
	for name, p := range map[string][]byte{"pkcs1": pkcs1, "pkcs8": pkcs8} {
		if _, err := ParsePrivateKey(string(p)); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := ParsePrivateKey("not pem SECRETTEXT"); err == nil || strings.Contains(err.Error(), "SECRETTEXT") {
		t.Errorf("bad key must fail without echoing it: %v", err)
	}
}

func TestInstallationTokenRequest(t *testing.T) {
	key := testKey(t)
	var gotBody map[string]any
	var gotAuth, gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth, gotPath = r.Header.Get("Authorization"), r.URL.Path
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		w.WriteHeader(201)
		_, _ = w.Write([]byte(`{"token":"ghs_abcdefghijklmnopqrstuvwxyz0123"}`))
	}))
	defer srv.Close()
	c := &Client{AppID: 7, Key: key, BaseURL: srv.URL, HTTP: srv.Client()}
	tok, err := c.InstallationToken(context.Background(), 99, "my-repo")
	if err != nil {
		t.Fatal(err)
	}
	if gotPath != "/app/installations/99/access_tokens" {
		t.Errorf("path %q", gotPath)
	}
	if !strings.HasPrefix(gotAuth, "Bearer ") || strings.Count(gotAuth, ".") != 2 {
		t.Errorf("auth header is not a JWT bearer")
	}
	repos, _ := gotBody["repositories"].([]any)
	if len(repos) != 1 || repos[0] != "my-repo" {
		t.Errorf("repositories = %v", gotBody["repositories"])
	}
	perms, _ := gotBody["permissions"].(map[string]any)
	if len(perms) != 2 || perms["contents"] != "read" || perms["statuses"] != "write" {
		t.Errorf("permissions = %v", gotBody["permissions"])
	}
	if len(gotBody) != 2 {
		t.Errorf("unexpected body keys: %v", gotBody)
	}
	if tok.String() != "[redacted]" || tok.Value() == "" {
		t.Error("token must print redacted but keep its value")
	}
}

func TestHeadCommitAndStatus(t *testing.T) {
	sha := strings.Repeat("a", 40)
	var statusBody map[string]string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "GET" && r.URL.Path == "/repos/o/r/commits/main":
			_, _ = w.Write([]byte(`{"sha":"` + sha + `","commit":{"message":"hello"}}`))
		case r.Method == "POST" && r.URL.Path == "/repos/o/r/statuses/"+sha:
			_ = json.NewDecoder(r.Body).Decode(&statusBody)
			w.WriteHeader(201)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	c := &Client{BaseURL: srv.URL, HTTP: srv.Client()}
	tok := NewToken("ghs_x")
	cm, err := c.HeadCommit(context.Background(), tok, "o/r", "main")
	if err != nil || cm.SHA != sha || cm.Message != "hello" {
		t.Fatalf("HeadCommit = %+v, %v", cm, err)
	}
	if _, err := c.HeadCommit(context.Background(), tok, "o/r", "gone"); err == nil {
		t.Fatal("missing branch must fail")
	}
	err = c.CreateStatus(context.Background(), tok, "o/r", sha, Status{State: "pending", Context: "modulo/build", TargetURL: "https://x/y", Description: "d"})
	if err != nil || statusBody["state"] != "pending" || statusBody["context"] != "modulo/build" {
		t.Fatalf("status: %v %v", err, statusBody)
	}
}
