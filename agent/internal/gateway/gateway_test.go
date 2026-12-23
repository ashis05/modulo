package gateway

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/golang-jwt/jwt/v5"
)

const (
	testHost   = "dbg-0123456789.platform.test"
	testIssuer = "https://team.cloudflareaccess.com"
	testAud    = "aud-of-the-database-app"
)

var (
	keyA = mustKey()
	keyB = mustKey()
	keyC = mustKey()
)

func mustKey() *rsa.PrivateKey {
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		panic(err)
	}
	return k
}

// ---- log capture ------------------------------------------------------

type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuf) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// ---- upstream ---------------------------------------------------------

type upstream struct {
	ln      net.Listener
	accepts atomic.Int64
	handler func(net.Conn)
}

func newUpstream(t *testing.T, h func(net.Conn)) *upstream {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	u := &upstream{ln: ln, handler: h}
	if h == nil {
		u.handler = func(c net.Conn) { _, _ = io.Copy(c, c); c.Close() }
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			u.accepts.Add(1)
			go u.handler(c)
		}
	}()
	return u
}

func (u *upstream) addr() string { return u.ln.Addr().String() }

// the real contract only allows 5432 and 6379, but the tests dial loopback
// ports; Validate is tested separately.

// ---- environment ------------------------------------------------------

type testEnv struct {
	t      *testing.T
	dir    string
	up     *upstream
	gw     *Gateway
	srv    *httptest.Server
	logs   *syncBuf
	cancel context.CancelFunc
}

type envOpt func(*Config)

func newEnv(t *testing.T, up *upstream, opts ...envOpt) *testEnv {
	t.Helper()
	if up == nil {
		up = newUpstream(t, nil)
	}
	e := &testEnv{t: t, dir: t.TempDir(), up: up, logs: &syncBuf{}}
	cfg := Config{
		Host: testHost, Upstream: up.addr(), Issuer: testIssuer, Audience: testAud,
		GrantsDir: e.dir, Poll: 30 * time.Millisecond,
	}
	for _, o := range opts {
		o(&cfg)
	}
	e.start(cfg)
	return e
}

// start builds the gateway from whatever files exist now.
func (e *testEnv) start(cfg Config) {
	log := slog.New(slog.NewTextHandler(e.logs, nil))
	e.gw = NewAccess(cfg, log)
	e.srv = httptest.NewServer(e.gw)
	ctx, cancel := context.WithCancel(context.Background())
	e.cancel = cancel
	go e.gw.Run(ctx)
	e.t.Cleanup(func() { cancel(); e.srv.CloseClientConnections(); e.srv.Close() })
}

func writeAtomic(t *testing.T, path string, b []byte) {
	t.Helper()
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, path); err != nil {
		t.Fatal(err)
	}
}

type testWin struct {
	ID, Email string
	Expires   time.Time
	Access    string
}

func hex8(s string) string {
	h := sha256.Sum256([]byte(s))
	return base64.RawURLEncoding.EncodeToString(h[:6])
}

func (e *testEnv) setGrants(ws ...testWin) {
	e.t.Helper()
	type w struct {
		WindowID  string `json:"window_id"`
		Email     string `json:"email"`
		ExpiresAt string `json:"expires_at"`
		Access    string `json:"access"`
	}
	doc := struct {
		Windows []w `json:"windows"`
	}{Windows: []w{}}
	for _, x := range ws {
		a := x.Access
		if a == "" {
			a = "read"
		}
		doc.Windows = append(doc.Windows, w{x.ID, x.Email, x.Expires.UTC().Format(time.RFC3339Nano), a})
	}
	b, _ := json.Marshal(doc)
	writeAtomic(e.t, filepath.Join(e.dir, grantsFile), b)
}

func certsJSON(keys map[string]*rsa.PrivateKey) []byte {
	type jwk struct {
		Kid string `json:"kid"`
		Kty string `json:"kty"`
		Alg string `json:"alg"`
		Use string `json:"use"`
		E   string `json:"e"`
		N   string `json:"n"`
	}
	var doc struct {
		Keys []jwk `json:"keys"`
	}
	for kid, k := range keys {
		e := big.NewInt(int64(k.E)).Bytes()
		doc.Keys = append(doc.Keys, jwk{kid, "RSA", "RS256", "sig",
			base64.RawURLEncoding.EncodeToString(e), base64.RawURLEncoding.EncodeToString(k.N.Bytes())})
	}
	b, _ := json.Marshal(doc)
	return b
}

func (e *testEnv) setCerts(keys map[string]*rsa.PrivateKey) {
	e.t.Helper()
	writeAtomic(e.t, filepath.Join(e.dir, certsFile), certsJSON(keys))
}

func (e *testEnv) standard(email string, ttl time.Duration) testWin {
	e.t.Helper()
	e.setCerts(map[string]*rsa.PrivateKey{"kidA": keyA})
	w := testWin{ID: "w-" + hex8(email), Email: email, Expires: time.Now().Add(ttl)}
	e.setGrants(w)
	e.sync()
	return w
}

// sync waits one poll cycle so the gateway has seen the files.
func (e *testEnv) sync() { e.gw.Reload() }

// ---- tokens -----------------------------------------------------------

type tok struct {
	iss    string
	aud    any
	email  any
	exp    time.Time
	kid    string
	key    *rsa.PrivateKey
	method jwt.SigningMethod
}

func (e *testEnv) token(mods ...func(*tok)) string {
	e.t.Helper()
	return makeToken(e.t, mods...)
}

func makeToken(t *testing.T, mods ...func(*tok)) string {
	t.Helper()
	k := tok{iss: testIssuer, aud: []string{testAud}, email: "alice@example.com",
		exp: time.Now().Add(time.Hour), kid: "kidA", key: keyA, method: jwt.SigningMethodRS256}
	for _, m := range mods {
		m(&k)
	}
	c := jwt.MapClaims{"iss": k.iss, "aud": k.aud, "exp": k.exp.Unix(), "iat": time.Now().Add(-time.Minute).Unix(), "sub": "u1"}
	if k.email != nil {
		c["email"] = k.email
	}
	tk := jwt.NewWithClaims(k.method, c)
	tk.Header["kid"] = k.kid
	var signer any = k.key
	switch k.method.Alg() {
	case "none":
		signer = jwt.UnsafeAllowNoneSignatureType
	case "HS256":
		signer = []byte("not-the-key")
	}
	s, err := tk.SignedString(signer)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// ---- client -----------------------------------------------------------

func (e *testEnv) dialHost(host, token string, hdr http.Header, sub []string, path string) (*websocket.Conn, *http.Response, error) {
	addr := e.srv.Listener.Addr().String()
	client := &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, n, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, n, addr)
		}}}
	h := http.Header{}
	for k, v := range hdr {
		h[k] = v
	}
	if token != "" {
		h.Set(accessHeader, token)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, resp, err := websocket.Dial(ctx, "ws://"+host+path, &websocket.DialOptions{
		HTTPClient: client, HTTPHeader: h, Subprotocols: sub, CompressionMode: websocket.CompressionDisabled})
	if c != nil {
		c.SetReadLimit(64 << 20)
	}
	return c, resp, err
}

func (e *testEnv) dial(token string) (*websocket.Conn, *http.Response, error) {
	return e.dialHost(testHost, token, nil, nil, "/")
}

func status(resp *http.Response) int {
	if resp == nil {
		return 0
	}
	return resp.StatusCode
}

func (e *testEnv) mustDial(token string) *websocket.Conn {
	e.t.Helper()
	c, resp, err := e.dial(token)
	if err != nil {
		e.t.Fatalf("dial: %v (status %d)", err, status(resp))
	}
	e.t.Cleanup(func() { c.CloseNow() })
	return c
}

func (e *testEnv) expectRefused(token string, want int) {
	e.t.Helper()
	c, resp, err := e.dial(token)
	if err == nil {
		c.CloseNow()
		e.t.Fatalf("expected refusal %d, got an open websocket", want)
	}
	if status(resp) != want {
		e.t.Fatalf("status = %d, want %d (err %v)", status(resp), want, err)
	}
}

func roundTrip(t *testing.T, c *websocket.Conn, msg []byte) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := c.Write(ctx, websocket.MessageBinary, msg); err != nil {
		t.Fatalf("write: %v", err)
	}
	var got []byte
	for len(got) < len(msg) {
		_, b, err := c.Read(ctx)
		if err != nil {
			t.Fatalf("read after %d bytes: %v", len(got), err)
		}
		got = append(got, b...)
	}
	if !bytes.Equal(got, msg) {
		t.Fatalf("echo mismatch")
	}
}

func waitFor(t *testing.T, d time.Duration, what string, cond func() bool) {
	t.Helper()
	end := time.Now().Add(d)
	for time.Now().Before(end) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

// readUntilClosed returns the close status and when it arrived.
func readUntilClosed(c *websocket.Conn, max time.Duration) (websocket.StatusCode, time.Time, error) {
	ctx, cancel := context.WithTimeout(context.Background(), max)
	defer cancel()
	for {
		_, _, err := c.Read(ctx)
		if err != nil {
			return websocket.CloseStatus(err), time.Now(), err
		}
	}
}

// ---- tests ------------------------------------------------------------

func TestHappyPathAndLargeTransfer(t *testing.T) {
	e := newEnv(t, nil)
	e.standard("alice@example.com", time.Hour)
	c := e.mustDial(e.token(func(k *tok) { k.email = "  Alice@Example.COM " }))
	roundTrip(t, c, []byte("hello"))
	big := make([]byte, 8<<20)
	_, _ = rand.Read(big)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	go func() {
		for off := 0; off < len(big); off += 60000 {
			end := min(off+60000, len(big))
			if err := c.Write(ctx, websocket.MessageBinary, big[off:end]); err != nil {
				return
			}
		}
	}()
	h := sha256.New()
	n := 0
	for n < len(big) {
		_, b, err := c.Read(ctx)
		if err != nil {
			t.Fatalf("read at %d: %v", n, err)
		}
		h.Write(b)
		n += len(b)
	}
	want := sha256.Sum256(big)
	if !bytes.Equal(h.Sum(nil), want[:]) {
		t.Fatal("8 MiB transfer corrupted")
	}
}

func TestAudArrayOrStringBothWork(t *testing.T) {
	e := newEnv(t, nil)
	e.standard("alice@example.com", time.Hour)
	c := e.mustDial(e.token(func(k *tok) { k.aud = testAud }))
	roundTrip(t, c, []byte("x"))
	c2 := e.mustDial(e.token(func(k *tok) { k.aud = []string{"other", testAud} }))
	roundTrip(t, c2, []byte("y"))
}

func TestTokenRefusalsNeverDial(t *testing.T) {
	e := newEnv(t, nil)
	e.standard("alice@example.com", time.Hour)
	rsaPub := x509.MarshalPKCS1PublicKey(&keyA.PublicKey)
	hs := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
		"iss": testIssuer, "aud": []string{testAud}, "exp": time.Now().Add(time.Hour).Unix(), "email": "alice@example.com"})
	hs.Header["kid"] = "kidA"
	hsPubKeySigned, _ := hs.SignedString(rsaPub) // classic key-confusion attempt

	cases := map[string]string{
		"missing":        "",
		"garbage":        "not.a.jwt",
		"wrong_key":      e.token(func(k *tok) { k.key = keyB }), // right kid, wrong signature
		"unknown_kid":    e.token(func(k *tok) { k.kid = "nope" }),
		"wrong_aud":      e.token(func(k *tok) { k.aud = []string{"the-other-access-app"} }),
		"no_aud":         e.token(func(k *tok) { k.aud = nil }),
		"wrong_iss":      e.token(func(k *tok) { k.iss = "https://evil.cloudflareaccess.com" }),
		"expired":        e.token(func(k *tok) { k.exp = time.Now().Add(-5 * time.Minute) }),
		"alg_none":       e.token(func(k *tok) { k.method = jwt.SigningMethodNone }),
		"hs256":          e.token(func(k *tok) { k.method = jwt.SigningMethodHS256 }),
		"hs256_pubkey":   hsPubKeySigned,
		"rs384":          e.token(func(k *tok) { k.method = jwt.SigningMethodRS384 }),
		"no_email":       e.token(func(k *tok) { k.email = nil }),
		"empty_email":    e.token(func(k *tok) { k.email = "  " }),
		"email_not_text": e.token(func(k *tok) { k.email = 7 }),
	}
	for name, tk := range cases {
		t.Run(name, func(t *testing.T) {
			e.expectRefused(tk, http.StatusUnauthorized)
		})
	}
	// A valid token for a token without exp.
	noExp := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.MapClaims{
		"iss": testIssuer, "aud": []string{testAud}, "email": "alice@example.com"})
	noExp.Header["kid"] = "kidA"
	s, _ := noExp.SignedString(keyA)
	e.expectRefused(s, http.StatusUnauthorized)
	// Tamper with the payload of a good token (email swap), keeping the signature.
	good := e.token()
	parts := strings.Split(good, ".")
	forged := base64.RawURLEncoding.EncodeToString([]byte(`{"iss":"` + testIssuer + `","aud":["` + testAud + `"],"exp":99999999999,"email":"alice@example.com"}`))
	e.expectRefused(parts[0]+"."+forged+"."+parts[2], http.StatusUnauthorized)
	if n := e.up.accepts.Load(); n != 0 {
		t.Fatalf("upstream was dialled %d times for refused tokens", n)
	}
}

func TestNoWindowIsRefusedBeforeDialling(t *testing.T) {
	e := newEnv(t, nil)
	e.standard("alice@example.com", time.Hour)
	e.expectRefused(e.token(func(k *tok) { k.email = "mallory@example.com" }), http.StatusForbidden)
	// An expired window in the file is not a window either.
	e.setGrants(testWin{ID: "w", Email: "alice@example.com", Expires: time.Now().Add(-time.Second)})
	e.sync()
	e.expectRefused(e.token(), http.StatusForbidden)
	if n := e.up.accepts.Load(); n != 0 {
		t.Fatalf("upstream dialled %d times", n)
	}
}

func TestWrongHostRefused(t *testing.T) {
	e := newEnv(t, nil)
	e.standard("alice@example.com", time.Hour)
	tk := e.token()
	for _, h := range []string{"dbg-aaaaaaaaaa.platform.test", "platform.test", "127.0.0.1", testHost + ".evil.com", "x." + testHost} {
		c, resp, err := e.dialHost(h, tk, nil, nil, "/")
		if err == nil {
			c.CloseNow()
			t.Fatalf("host %q accepted", h)
		}
		if status(resp) != http.StatusNotFound {
			t.Fatalf("host %q: status %d", h, status(resp))
		}
	}
	if n := e.up.accepts.Load(); n != 0 {
		t.Fatal("dialled for a wrong host")
	}
	// The right host with a port and in upper case is fine.
	c, _, err := e.dialHost(strings.ToUpper(testHost), tk, nil, nil, "/")
	if err != nil {
		t.Fatalf("right host (upper case, with port) refused: %v", err)
	}
	c.CloseNow()
}

func TestNotAWebSocketRequest(t *testing.T) {
	e := newEnv(t, nil)
	e.standard("alice@example.com", time.Hour)
	req, _ := http.NewRequest("GET", e.srv.URL+"/", nil)
	req.Host = testHost
	req.Header.Set(accessHeader, e.token())
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("status %d", resp.StatusCode)
	}
	// Unauthenticated plain GET is 401 and says nothing else.
	req2, _ := http.NewRequest("GET", e.srv.URL+"/", nil)
	req2.Host = testHost
	resp2, err := http.DefaultClient.Do(req2)
	if err != nil {
		t.Fatal(err)
	}
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusUnauthorized {
		t.Fatalf("status %d", resp2.StatusCode)
	}
	if e.up.accepts.Load() != 0 {
		t.Fatal("dialled")
	}
}

func TestWindowExpiryCutsLiveAndRefusesNewHandshakes(t *testing.T) {
	e := newEnv(t, nil)
	w := e.standard("alice@example.com", 800*time.Millisecond)
	c := e.mustDial(e.token())
	roundTrip(t, c, []byte("ping"))
	code, at, _ := readUntilClosed(c, 5*time.Second)
	if code != websocket.StatusPolicyViolation {
		t.Fatalf("close code = %d, want 1008", code)
	}
	if d := at.Sub(w.Expires); d > time.Second || d < -50*time.Millisecond {
		t.Fatalf("cut %v after expires_at, want within 1 s", d)
	}
	// Post-deadline handshake refusal: the client's local listener reconnects by itself.
	before := e.up.accepts.Load()
	for i := 0; i < 3; i++ {
		e.expectRefused(e.token(), http.StatusForbidden)
	}
	if e.up.accepts.Load() != before {
		t.Fatal("upstream dialled after the deadline")
	}
	waitFor(t, 3*time.Second, "slot release", func() bool { return e.gw.ActiveConns() == 0 })
}

func TestWindowExpiryCutsMidStream(t *testing.T) {
	flood := newUpstream(t, func(c net.Conn) {
		defer c.Close()
		buf := make([]byte, 8192)
		for {
			if _, err := c.Write(buf); err != nil {
				return
			}
			time.Sleep(time.Millisecond)
		}
	})
	e := newEnv(t, flood)
	w := e.standard("alice@example.com", 700*time.Millisecond)
	c := e.mustDial(e.token())
	code, at, _ := readUntilClosed(c, 5*time.Second)
	if code != websocket.StatusPolicyViolation || at.Sub(w.Expires) > time.Second {
		t.Fatalf("code=%d late=%v", code, at.Sub(w.Expires))
	}
}

func TestRemovalFromGrantsCutsWithinSixSecondsDefaultPoll(t *testing.T) {
	if testing.Short() {
		t.Skip("uses the real 5 s poll")
	}
	e := newEnv(t, nil, func(c *Config) { c.Poll = 5 * time.Second })
	e.standard("alice@example.com", time.Hour)
	c := e.mustDial(e.token())
	roundTrip(t, c, []byte("a"))
	removed := time.Now()
	e.setGrants()
	code, at, _ := readUntilClosed(c, 8*time.Second)
	if code != websocket.StatusPolicyViolation {
		t.Fatalf("code = %d", code)
	}
	if d := at.Sub(removed); d > 6*time.Second {
		t.Fatalf("cut after %v, want within 6 s", d)
	}
}

func TestWindowChangesWhileLive(t *testing.T) {
	e := newEnv(t, nil)
	e.standard("alice@example.com", time.Hour)
	c := e.mustDial(e.token())
	// Same window moved earlier: the timer follows the file.
	e.setGrants(testWin{ID: "w-" + hex8("alice@example.com"), Email: "alice@example.com", Expires: time.Now().Add(400 * time.Millisecond)})
	code, _, _ := readUntilClosed(c, 3*time.Second)
	if code != websocket.StatusPolicyViolation {
		t.Fatalf("shortened window: code %d", code)
	}
	// A window id that now belongs to a different email cuts the connection.
	e.setGrants(testWin{ID: "w1", Email: "alice@example.com", Expires: time.Now().Add(time.Hour)})
	e.sync()
	c2 := e.mustDial(e.token())
	e.setGrants(testWin{ID: "w1", Email: "bob@example.com", Expires: time.Now().Add(time.Hour)})
	if code, _, _ := readUntilClosed(c2, 3*time.Second); code != websocket.StatusPolicyViolation {
		t.Fatalf("reassigned window: code %d", code)
	}
	// Extended: stays up.
	e.setGrants(testWin{ID: "w2", Email: "alice@example.com", Expires: time.Now().Add(500 * time.Millisecond)})
	e.sync()
	c3 := e.mustDial(e.token())
	e.setGrants(testWin{ID: "w2", Email: "alice@example.com", Expires: time.Now().Add(time.Hour)})
	time.Sleep(900 * time.Millisecond)
	roundTrip(t, c3, []byte("still here"))
}

func TestGrantsMissingOrCorruptAtStart(t *testing.T) {
	for name, content := range map[string]string{"missing": "", "empty": " ", "garbage": "{not json", "wrong_shape": `{"windows":"x"}`, "array": `[1,2]`} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			writeAtomic(t, filepath.Join(dir, certsFile), certsJSON(map[string]*rsa.PrivateKey{"kidA": keyA}))
			if name != "missing" {
				writeAtomic(t, filepath.Join(dir, grantsFile), []byte(content))
			}
			e := &testEnv{t: t, dir: dir, up: newUpstream(t, nil), logs: &syncBuf{}}
			e.start(Config{Host: testHost, Upstream: e.up.addr(), Issuer: testIssuer, Audience: testAud, GrantsDir: dir, Poll: 30 * time.Millisecond})
			e.expectRefused(e.token(), http.StatusForbidden)
			// The file appearing later opens the door, with no restart.
			e.setGrants(testWin{ID: "w", Email: "alice@example.com", Expires: time.Now().Add(time.Hour)})
			waitFor(t, 3*time.Second, "grants picked up", func() bool {
				c, _, err := e.dial(e.token())
				if err == nil {
					c.CloseNow()
				}
				return err == nil
			})
		})
	}
}

func TestGrantsBadWhileRunningCutsAndRecovers(t *testing.T) {
	cases := map[string]func(e *testEnv){
		"corrupt": func(e *testEnv) { writeAtomic(t, filepath.Join(e.dir, grantsFile), []byte("{{{")) },
		"deleted": func(e *testEnv) { os.Remove(filepath.Join(e.dir, grantsFile)) },
		"empty":   func(e *testEnv) { writeAtomic(t, filepath.Join(e.dir, grantsFile), nil) },
	}
	for name, breakIt := range cases {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t, nil)
			w := e.standard("alice@example.com", time.Hour)
			c := e.mustDial(e.token())
			roundTrip(t, c, []byte("ok"))
			breakIt(e)
			if code, _, _ := readUntilClosed(c, 3*time.Second); code != websocket.StatusPolicyViolation {
				t.Fatalf("code %d", code)
			}
			e.expectRefused(e.token(), http.StatusForbidden)
			e.setGrants(w)
			waitFor(t, 3*time.Second, "recovery", func() bool {
				c, _, err := e.dial(e.token())
				if err == nil {
					c.CloseNow()
				}
				return err == nil
			})
		})
	}
}

func TestGrantsEntriesAreValidated(t *testing.T) {
	future := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	good := `{"window_id":"g","email":"good@example.com","expires_at":"` + future + `","access":"read"}`
	for name, bad := range map[string]string{
		"no_id":       `{"email":"a@example.com","expires_at":"` + future + `","access":"read"}`,
		"no_email":    `{"window_id":"x","expires_at":"` + future + `","access":"read"}`,
		"bad_time":    `{"window_id":"x","email":"a@example.com","expires_at":"tomorrow","access":"read"}`,
		"bad_access":  `{"window_id":"x","email":"a@example.com","expires_at":"` + future + `","access":"root"}`,
		"empty_email": `{"window_id":"x","email":" ","expires_at":"` + future + `","access":"read"}`,
	} {
		s, err := parseGrants([]byte(`{"windows":[` + bad + `,` + good + `]}`))
		if err != nil || len(s.byID) != 1 || s.byID["g"].ID != "g" {
			t.Fatalf("%s: err=%v windows=%d", name, err, len(s.byID))
		}
	}
	// Two windows for one email: the later one wins.
	later := time.Now().Add(2 * time.Hour).UTC().Format(time.RFC3339)
	s, _ := parseGrants([]byte(`{"windows":[
	  {"window_id":"a","email":"A@x.com","expires_at":"` + future + `","access":"read"},
	  {"window_id":"b","email":"a@x.com","expires_at":"` + later + `","access":"write"}]}`))
	if len(s.byID) != 1 || s.byEmail["a@x.com"].ID != "b" {
		t.Fatalf("duplicate email not resolved: %+v", s.byID)
	}
}

func TestCertsMissingAtStartRefusesEverythingThenRecovers(t *testing.T) {
	dir := t.TempDir()
	e := &testEnv{t: t, dir: dir, up: newUpstream(t, nil), logs: &syncBuf{}}
	e.setGrants(testWin{ID: "w", Email: "alice@example.com", Expires: time.Now().Add(time.Hour)})
	e.start(Config{Host: testHost, Upstream: e.up.addr(), Issuer: testIssuer, Audience: testAud, GrantsDir: dir, Poll: 30 * time.Millisecond})
	e.expectRefused(e.token(), http.StatusUnauthorized)
	e.setCerts(map[string]*rsa.PrivateKey{"kidA": keyA})
	waitFor(t, 3*time.Second, "certs picked up", func() bool {
		c, _, err := e.dial(e.token())
		if err == nil {
			c.CloseNow()
		}
		return err == nil
	})
}

func TestCertsCorruptAtStartRefuses(t *testing.T) {
	for name, body := range map[string]string{"garbage": "<html>", "no_keys": `{"keys":[]}`, "ec_only": `{"keys":[{"kid":"k","kty":"EC"}]}`, "small_rsa": `{"keys":[{"kid":"kidA","kty":"RSA","n":"AQAB","e":"AQAB"}]}`} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			e := &testEnv{t: t, dir: dir, up: newUpstream(t, nil), logs: &syncBuf{}}
			e.setGrants(testWin{ID: "w", Email: "alice@example.com", Expires: time.Now().Add(time.Hour)})
			writeAtomic(t, filepath.Join(dir, certsFile), []byte(body))
			e.start(Config{Host: testHost, Upstream: e.up.addr(), Issuer: testIssuer, Audience: testAud, GrantsDir: dir, Poll: 30 * time.Millisecond})
			e.expectRefused(e.token(), http.StatusUnauthorized)
		})
	}
}

func TestCertsBadWhileRunningKeepsLastGoodKeys(t *testing.T) {
	e := newEnv(t, nil)
	e.standard("alice@example.com", time.Hour)
	roundTrip(t, e.mustDial(e.token()), []byte("1"))
	for _, body := range []string{"<html>502 bad gateway</html>", `{"keys":[]}`, ""} {
		writeAtomic(t, filepath.Join(e.dir, certsFile), []byte(body))
		time.Sleep(120 * time.Millisecond) // several polls
		roundTrip(t, e.mustDial(e.token()), []byte("2"))
	}
	os.Remove(filepath.Join(e.dir, certsFile))
	time.Sleep(120 * time.Millisecond)
	roundTrip(t, e.mustDial(e.token()), []byte("3"))
}

func TestKeyRotationInCertsJSON(t *testing.T) {
	e := newEnv(t, nil)
	e.standard("alice@example.com", time.Hour)
	tokA := e.token()
	tokB := e.token(func(k *tok) { k.kid, k.key = "kidB", keyB })
	e.expectRefused(tokB, http.StatusUnauthorized) // not published yet

	// Overlap: both keys published.
	e.setCerts(map[string]*rsa.PrivateKey{"kidA": keyA, "kidB": keyB})
	e.sync()
	roundTrip(t, e.mustDial(tokA), []byte("a"))
	roundTrip(t, e.mustDial(tokB), []byte("b"))

	// Old key retired: tokens signed by it stop working with no restart.
	e.setCerts(map[string]*rsa.PrivateKey{"kidB": keyB})
	e.sync()
	e.expectRefused(tokA, http.StatusUnauthorized)
	roundTrip(t, e.mustDial(tokB), []byte("b2"))

	// A retired kid cannot be revived by signing with a different key.
	e.expectRefused(e.token(func(k *tok) { k.kid, k.key = "kidB", keyC }), http.StatusUnauthorized)
}

func TestCertsAsX509PublicCerts(t *testing.T) {
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &keyC.PublicKey, keyC)
	if err != nil {
		t.Fatal(err)
	}
	pemb := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	body, _ := json.Marshal(map[string]any{"public_certs": []map[string]string{{"kid": "kidC", "cert": string(pemb)}}})
	m, err := parseCerts(body)
	if err != nil || m["kidC"] == nil || m["kidC"].N.Cmp(keyC.N) != 0 {
		t.Fatalf("public_certs not parsed: %v", err)
	}
}

func TestClientCannotChooseTheUpstream(t *testing.T) {
	decoy := newUpstream(t, nil)
	e := newEnv(t, nil)
	e.standard("alice@example.com", time.Hour)
	tk := e.token()
	hdr := http.Header{}
	for _, h := range []string{"X-Upstream", "X-Forwarded-Host", "X-Target", "Forwarded"} {
		hdr.Set(h, decoy.addr())
	}
	paths := []string{"/", "/" + decoy.addr(), "/?upstream=" + decoy.addr() + "&host=" + decoy.addr(), "/tcp/" + decoy.addr()}
	for _, p := range paths {
		c, _, err := e.dialHost(testHost, tk, hdr, []string{decoy.addr(), "postgresql"}, p)
		if err != nil {
			t.Fatalf("path %q: %v", p, err)
		}
		roundTrip(t, c, []byte(decoy.addr())) // bytes that look like an address are only bytes
		c.CloseNow()
	}
	if n := decoy.accepts.Load(); n != 0 {
		t.Fatalf("decoy dialled %d times", n)
	}
	if n := e.up.accepts.Load(); n != int64(len(paths)) {
		t.Fatalf("fixed upstream dialled %d times, want %d", n, len(paths))
	}
}

func TestUpstreamClosesFirst(t *testing.T) {
	up := newUpstream(t, func(c net.Conn) {
		_, _ = c.Write([]byte("bye"))
		c.Close()
	})
	e := newEnv(t, up)
	e.standard("alice@example.com", time.Hour)
	c := e.mustDial(e.token())
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, b, err := c.Read(ctx)
	if err != nil || string(b) != "bye" {
		t.Fatalf("got %q, %v", b, err)
	}
	_, _, err = c.Read(ctx)
	if websocket.CloseStatus(err) != websocket.StatusNormalClosure {
		t.Fatalf("close status %d (%v), want 1000", websocket.CloseStatus(err), err)
	}
	waitFor(t, 3*time.Second, "slot release", func() bool { return e.gw.ActiveConns() == 0 })
}

func TestClientClosesFirstClosesUpstream(t *testing.T) {
	var closed atomic.Bool
	up := newUpstream(t, func(c net.Conn) {
		_, _ = io.Copy(io.Discard, c)
		closed.Store(true)
		c.Close()
	})
	e := newEnv(t, up)
	e.standard("alice@example.com", time.Hour)
	c := e.mustDial(e.token())
	_ = c.Write(context.Background(), websocket.MessageBinary, []byte("x"))
	c.Close(websocket.StatusNormalClosure, "")
	waitFor(t, 3*time.Second, "upstream closed", closed.Load)
	waitFor(t, 3*time.Second, "slot release", func() bool { return e.gw.ActiveConns() == 0 })
}

func TestClientVanishingIsDetected(t *testing.T) {
	e := newEnv(t, nil)
	e.standard("alice@example.com", time.Hour)
	c := e.mustDial(e.token())
	roundTrip(t, c, []byte("x"))
	c.CloseNow() // no close frame: shows as 1006 on the other side
	waitFor(t, 3*time.Second, "slot release", func() bool { return e.gw.ActiveConns() == 0 })
}

func TestTextFramesRefused(t *testing.T) {
	e := newEnv(t, nil)
	e.standard("alice@example.com", time.Hour)
	c := e.mustDial(e.token())
	_ = c.Write(context.Background(), websocket.MessageText, []byte("hi"))
	if code, _, _ := readUntilClosed(c, 3*time.Second); code != websocket.StatusUnsupportedData {
		t.Fatalf("code %d", code)
	}
}

func TestSlowReaderIsBoundedAndCut(t *testing.T) {
	var written atomic.Int64
	flood := newUpstream(t, func(c net.Conn) {
		defer c.Close()
		buf := make([]byte, 64<<10)
		for {
			n, err := c.Write(buf)
			written.Add(int64(n))
			if err != nil {
				return
			}
		}
	})
	e := newEnv(t, flood, func(c *Config) { c.WriteTimeout = 800 * time.Millisecond })
	e.standard("alice@example.com", time.Hour)
	c := e.mustDial(e.token()) // never reads
	_ = c
	time.Sleep(600 * time.Millisecond)
	w1 := written.Load()
	time.Sleep(200 * time.Millisecond)
	var ms runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&ms)
	if w1 > 128<<20 {
		t.Fatalf("upstream wrote %d MiB into a client that reads nothing", w1>>20)
	}
	if ms.HeapAlloc > 64<<20 {
		t.Fatalf("heap %d MiB with a stalled reader", ms.HeapAlloc>>20)
	}
	// Stalled: further growth is nil or tiny.
	if w2 := written.Load(); w2-w1 > 1<<20 {
		t.Fatalf("still flowing into a stalled reader: +%d bytes in 200 ms", w2-w1)
	}
	waitFor(t, 10*time.Second, "stalled connection cut", func() bool { return e.gw.ActiveConns() == 0 })
	if w := written.Load(); w > 128<<20 {
		t.Fatalf("upstream wrote %d MiB", w>>20)
	}
}

func TestSlowReaderThatResumesGetsEveryByte(t *testing.T) {
	const total = 6 << 20
	payload := make([]byte, total)
	_, _ = rand.Read(payload)
	up := newUpstream(t, func(c net.Conn) { _, _ = c.Write(payload); c.Close() })
	e := newEnv(t, up)
	e.standard("alice@example.com", time.Hour)
	c := e.mustDial(e.token())
	time.Sleep(500 * time.Millisecond) // reader is slow to start
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var got []byte
	for len(got) < total {
		_, b, err := c.Read(ctx)
		if err != nil {
			t.Fatalf("after %d bytes: %v", len(got), err)
		}
		got = append(got, b...)
		time.Sleep(time.Millisecond)
	}
	if !bytes.Equal(got, payload) {
		t.Fatal("data corrupted")
	}
}

func TestPerWindowConnectionCap(t *testing.T) {
	e := newEnv(t, nil, func(c *Config) { c.MaxPerWindow = 5 })
	e.setCerts(map[string]*rsa.PrivateKey{"kidA": keyA})
	e.setGrants(
		testWin{ID: "wa", Email: "alice@example.com", Expires: time.Now().Add(time.Hour)},
		testWin{ID: "wb", Email: "bob@example.com", Expires: time.Now().Add(time.Hour)})
	e.sync()
	alice, bob := e.token(), e.token(func(k *tok) { k.email = "bob@example.com" })
	var open []*websocket.Conn
	for i := 0; i < 5; i++ {
		open = append(open, e.mustDial(alice))
	}
	// The upstream accepts asynchronously: let every one of the five dials be
	// counted before the snapshot, or a late accept looks like a sixth dial.
	waitFor(t, 5*time.Second, "five upstream accepts", func() bool { return e.up.accepts.Load() >= 5 })
	before := e.up.accepts.Load()
	e.expectRefused(alice, http.StatusTooManyRequests)
	time.Sleep(200 * time.Millisecond)
	if e.up.accepts.Load() != before {
		t.Fatal("a refused sixth connection dialled the upstream")
	}
	// Another window has its own budget.
	roundTrip(t, e.mustDial(bob), []byte("bob"))
	// Closing one frees a slot.
	open[0].Close(websocket.StatusNormalClosure, "")
	waitFor(t, 3*time.Second, "slot freed", func() bool {
		c, _, err := e.dial(alice)
		if err == nil {
			open = append(open, c)
		}
		return err == nil
	})
	for _, c := range open {
		c.CloseNow()
	}
}

func TestCapSurvivesConcurrentBurst(t *testing.T) {
	e := newEnv(t, nil, func(c *Config) { c.MaxPerWindow = 5 })
	e.standard("alice@example.com", time.Hour)
	tk := e.token()
	var wg sync.WaitGroup
	var ok, refused atomic.Int64
	var mu sync.Mutex
	var conns []*websocket.Conn
	for i := 0; i < 40; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c, resp, err := e.dial(tk)
			if err == nil {
				ok.Add(1)
				mu.Lock()
				conns = append(conns, c)
				mu.Unlock()
			} else if status(resp) == http.StatusTooManyRequests {
				refused.Add(1)
			}
		}()
	}
	wg.Wait()
	if ok.Load() != 5 || refused.Load() != 35 {
		t.Fatalf("ok=%d refused=%d, want 5 and 35", ok.Load(), refused.Load())
	}
	for _, c := range conns {
		c.CloseNow()
	}
}

func TestByteIdleLimit(t *testing.T) {
	e := newEnv(t, nil, func(c *Config) { c.IdleLimit = 300 * time.Millisecond })
	e.standard("alice@example.com", time.Hour)
	busy := e.mustDial(e.token())
	// Traffic keeps a connection alive past the limit.
	for i := 0; i < 6; i++ {
		roundTrip(t, busy, []byte("tick"))
		time.Sleep(100 * time.Millisecond)
	}
	// Silence does not.
	start := time.Now()
	code, at, _ := readUntilClosed(busy, 3*time.Second)
	if code != websocket.StatusGoingAway {
		t.Fatalf("code %d", code)
	}
	if d := at.Sub(start); d < 150*time.Millisecond || d > 1500*time.Millisecond {
		t.Fatalf("idle cut after %v", d)
	}
}

func TestPingKeepsReadersAliveAndDropsDeadPeers(t *testing.T) {
	e := newEnv(t, nil, func(c *Config) { c.PingEvery = 40 * time.Millisecond; c.PingTimeout = 150 * time.Millisecond })
	e.standard("alice@example.com", time.Hour)

	// A client that keeps reading answers pings (the library does it) and lives on.
	live := e.mustDial(e.token())
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	got := make(chan struct{}, 1)
	go func() {
		for {
			if _, _, err := live.Read(ctx); err != nil {
				return
			}
			select {
			case got <- struct{}{}:
			default:
			}
		}
	}()
	time.Sleep(500 * time.Millisecond)
	if err := live.Write(ctx, websocket.MessageBinary, []byte("alive")); err != nil {
		t.Fatalf("pinged connection died: %v", err)
	}
	select {
	case <-got:
	case <-time.After(3 * time.Second):
		t.Fatal("no echo on a connection that answers pings")
	}

	// A peer that never reads never answers a ping and is dropped.
	dead := e.mustDial(e.token())
	_ = dead
	waitFor(t, 3*time.Second, "dead peer dropped", func() bool { return e.gw.ActiveConns() == 1 })
}

func TestNoSecretsInLogs(t *testing.T) {
	e := newEnv(t, nil)
	e.standard("alice@example.com", time.Hour)
	good := e.token()
	bad := e.token(func(k *tok) { k.aud = []string{"other"} })
	c := e.mustDial(good)
	roundTrip(t, c, []byte("SELECT secret_password FROM users"))
	e.expectRefused(bad, http.StatusUnauthorized)
	e.expectRefused(e.token(func(k *tok) { k.email = "mallory@example.com" }), http.StatusForbidden)
	c.Close(websocket.StatusNormalClosure, "")
	waitFor(t, 3*time.Second, "close logged", func() bool { return strings.Contains(e.logs.String(), "closed") })
	logs := e.logs.String()
	for _, secret := range []string{good, bad, strings.Split(good, ".")[1], strings.Split(good, ".")[2],
		"alice@example.com", "mallory@example.com", "secret_password", "SELECT", testAud, "BEGIN"} {
		if strings.Contains(logs, secret) {
			t.Fatalf("log leaks %q:\n%s", secret[:min(len(secret), 12)], logs)
		}
	}
	for _, want := range []string{"window=" + "w-" + hex8("alice@example.com"), "bytes_up=", "dur_ms=", "reason=jwt_aud_mismatch", "reason=no_window"} {
		if !strings.Contains(logs, want) {
			t.Fatalf("log lacks %q:\n%s", want, logs)
		}
	}
}

func TestConfigValidate(t *testing.T) {
	ok := Config{Host: testHost, Upstream: "test-db:5432", Issuer: testIssuer, Audience: "a", GrantsDir: "/grants"}
	if err := ok.Validate(); err != nil {
		t.Fatal(err)
	}
	ok.Upstream = "test-redis:6379"
	if err := ok.Validate(); err != nil {
		t.Fatal(err)
	}
	mut := map[string]func(c *Config){
		"no_host":       func(c *Config) { c.Host = "" },
		"host_with_url": func(c *Config) { c.Host = "https://x" },
		"host_port":     func(c *Config) { c.Host = "x:80" },
		"no_upstream":   func(c *Config) { c.Upstream = "" },
		"no_port":       func(c *Config) { c.Upstream = "db" },
		"other_port":    func(c *Config) { c.Upstream = "db:22" },
		"no_issuer":     func(c *Config) { c.Issuer = "" },
		"http_issuer":   func(c *Config) { c.Issuer = "http://team.cloudflareaccess.com" },
		"issuer_path":   func(c *Config) { c.Issuer = "https://team.cloudflareaccess.com/x" },
		"no_aud":        func(c *Config) { c.Audience = "" },
	}
	for name, f := range mut {
		c := ok
		f(&c)
		if err := c.Validate(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestIssuerTrailingSlashTolerated(t *testing.T) {
	e := newEnv(t, nil, func(c *Config) { c.Issuer = testIssuer + "/" })
	e.standard("alice@example.com", time.Hour)
	roundTrip(t, e.mustDial(e.token()), []byte("x"))
}

// A static guard: the gateway must never grow a Docker client or a database driver.
func TestNoDockerOrDatabaseImports(t *testing.T) {
	files, _ := filepath.Glob("*.go")
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, bad := range []string{"moby/", "docker/", "jackc/pgx", "database/sql", "net/http/httputil", "ReverseProxy"} {
			if bytes.Contains(b, []byte(bad)) {
				t.Errorf("%s mentions %q", f, bad)
			}
		}
	}
}

var _ = errors.New
