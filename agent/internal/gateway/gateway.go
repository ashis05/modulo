package gateway

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
)

const (
	maxMessage = 4 << 20 // largest single WebSocket message accepted from the client
	copyBuf    = 32 << 10
)

// Gateway bridges WebSocket connections to one fixed upstream.
type Gateway struct {
	cfg Config
	fd  FrontDoor
	log *slog.Logger

	// reloadMu makes read-and-swap of grants.json one step: two reloads that race
	// (a handshake and the poll) cannot swap in the older read after the newer.
	reloadMu sync.Mutex
	// load reads the grants file (tests replace it).
	load func(path string) (*snapshot, error)

	mu    sync.Mutex
	snap  *snapshot
	count map[string]int // open connections per window id
	conns map[*conn]struct{}

	grantsErr atomic.Bool // last grants load failed (to log transitions only)
	certsErr  atomic.Bool
}

// New builds a gateway and loads both files once. A missing or bad file is not
// an error: no windows means everything is refused.
func New(cfg Config, fd FrontDoor, log *slog.Logger) *Gateway {
	cfg.defaults()
	if log == nil {
		log = slog.Default()
	}
	g := &Gateway{cfg: cfg, fd: fd, log: log, snap: emptySnapshot(),
		count: map[string]int{}, conns: map[*conn]struct{}{}}
	g.Reload()
	return g
}

// NewAccess is New with the Access JWT front door reading certs.json from the
// grants directory.
func NewAccess(cfg Config, log *slog.Logger) *Gateway {
	return New(cfg, NewAccessJWT(cfg.Issuer, cfg.Audience, filepath.Join(cfg.GrantsDir, certsFile)), log)
}

// Run re-reads grants.json and the front door's keys every Poll until ctx ends.
func (g *Gateway) Run(ctx context.Context) {
	t := time.NewTicker(g.cfg.Poll)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			g.Reload()
		}
	}
}

// Reload re-reads both files now. grants.json missing or invalid means no open
// windows, and every live connection is cut. A bad certs.json keeps old keys.
func (g *Gateway) Reload() {
	g.reloadGrants()
	if err := g.fd.Refresh(); err != nil {
		if g.certsErr.CompareAndSwap(false, true) {
			g.log.Warn("certs unusable (last good keys, if any, stay in use)", "err", errKind(err))
		}
	} else {
		g.certsErr.Store(false)
	}
}

// reloadGrants re-reads grants.json (at most maxFileBytes) and swaps the
// snapshot. Run on every handshake after the identity is verified, so a window
// the agent has just opened or replaced is seen at once and not up to Poll
// later. Fails closed: an unreadable file is no open windows.
func (g *Gateway) reloadGrants() {
	g.reloadMu.Lock()
	defer g.reloadMu.Unlock()
	load := g.load
	if load == nil {
		load = loadGrants
	}
	s, err := load(filepath.Join(g.cfg.GrantsDir, grantsFile))
	if err != nil {
		if g.grantsErr.CompareAndSwap(false, true) {
			g.log.Warn("grants unreadable, treating as no open windows", "err", errKind(err))
		}
	} else if g.grantsErr.CompareAndSwap(true, false) {
		g.log.Info("grants readable again")
	}
	g.setSnapshot(s)
}

func errKind(err error) string {
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return "missing"
	case strings.HasPrefix(err.Error(), "parse"), strings.HasPrefix(err.Error(), "no usable"):
		return "parse"
	default:
		return "read"
	}
}

// ActiveConns is the number of live connections (tests and diagnostics).
func (g *Gateway) ActiveConns() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return len(g.conns)
}

type conn struct {
	winID, email string
	done         chan struct{}
	once         sync.Once
	code         websocket.StatusCode
	why          string

	tmu   sync.Mutex
	timer *time.Timer
}

func (c *conn) finish(code websocket.StatusCode, why string) {
	c.once.Do(func() {
		c.code, c.why = code, why
		close(c.done)
	})
}

func (c *conn) setExpiry(d time.Duration) {
	c.tmu.Lock()
	defer c.tmu.Unlock()
	if d < 0 {
		d = 0
	}
	if c.timer == nil {
		c.timer = time.AfterFunc(d, func() { c.finish(websocket.StatusPolicyViolation, "window_expired") })
	} else {
		c.timer.Reset(d)
	}
}

func (c *conn) stopTimer() {
	c.tmu.Lock()
	if c.timer != nil {
		c.timer.Stop()
	}
	c.tmu.Unlock()
}

func (g *Gateway) setSnapshot(s *snapshot) {
	now := g.cfg.Now()
	var cut []*conn
	g.mu.Lock()
	g.snap = s
	for c := range g.conns {
		w, ok := s.byID[c.winID]
		if !ok || w.Email != c.email {
			cut = append(cut, c)
			continue
		}
		c.setExpiry(w.Expires.Sub(now))
	}
	g.mu.Unlock()
	for _, c := range cut {
		c.finish(websocket.StatusPolicyViolation, "window_closed")
	}
}

// admit finds the caller's open window, enforces the per-window cap and
// registers the connection, all under one lock so a concurrent snapshot swap
// cannot slip a connection past a removal.
func (g *Gateway) admit(email string) (*conn, string) {
	now := g.cfg.Now()
	g.mu.Lock()
	defer g.mu.Unlock()
	w, ok := g.snap.find(email, now)
	if !ok {
		return nil, "no_window"
	}
	if g.count[w.ID] >= g.cfg.MaxPerWindow {
		return nil, "window_cap"
	}
	c := &conn{winID: w.ID, email: email, done: make(chan struct{})}
	c.setExpiry(w.Expires.Sub(now))
	g.count[w.ID]++
	g.conns[c] = struct{}{}
	return c, ""
}

func (g *Gateway) release(c *conn) {
	c.stopTimer()
	g.mu.Lock()
	delete(g.conns, c)
	if g.count[c.winID]--; g.count[c.winID] <= 0 {
		delete(g.count, c.winID)
	}
	g.mu.Unlock()
}

func emailHash(e string) string {
	s := sha256.Sum256([]byte(e))
	return hex.EncodeToString(s[:])[:8]
}

func hostOnly(h string) string {
	if hh, _, err := net.SplitHostPort(h); err == nil {
		h = hh
	}
	return strings.TrimSuffix(strings.TrimSuffix(strings.TrimPrefix(h, "["), "]"), ".")
}

func isUpgrade(r *http.Request) bool {
	if !strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
		return false
	}
	for _, v := range r.Header.Values("Connection") {
		for _, t := range strings.Split(v, ",") {
			if strings.EqualFold(strings.TrimSpace(t), "upgrade") {
				return true
			}
		}
	}
	return false
}

func (g *Gateway) refuse(w http.ResponseWriter, status int, reason string) {
	g.log.Info("refused", "reason", reason)
	http.Error(w, http.StatusText(status), status)
}

// Handler returns the gateway as an http.Handler.
func (g *Gateway) Handler() http.Handler { return g }

// ServeHTTP accepts a WebSocket on any path for the configured host only.
// Order matters: host, identity, window and cap are all settled before the
// upstream is dialled.
func (g *Gateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !strings.EqualFold(hostOnly(r.Host), g.cfg.Host) {
		g.refuse(w, http.StatusNotFound, "host")
		return
	}
	email, err := g.fd.Identify(r, g.cfg.Now())
	if err != nil {
		var d Denied
		reason := "invalid"
		if errors.As(err, &d) {
			reason = string(d)
		}
		g.refuse(w, http.StatusUnauthorized, "jwt_"+reason)
		return
	}
	if !isUpgrade(r) {
		g.refuse(w, http.StatusBadRequest, "not_websocket")
		return
	}
	g.reloadGrants() // see a window the agent has just opened or replaced
	c, why := g.admit(email)
	if c == nil {
		status := http.StatusForbidden
		if why == "window_cap" {
			status = http.StatusTooManyRequests
		}
		g.refuse(w, status, why)
		return
	}
	defer g.release(c)

	start := time.Now()
	tc, err := net.DialTimeout("tcp", g.cfg.Upstream, g.cfg.DialTimeout)
	if err != nil {
		g.log.Warn("upstream dial failed", "window", c.winID)
		http.Error(w, "bad gateway", http.StatusBadGateway)
		return
	}
	ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{CompressionMode: websocket.CompressionDisabled})
	if err != nil {
		tc.Close()
		g.log.Info("refused", "reason", "upgrade_failed")
		return
	}
	up, down := g.pipe(c, ws, tc)
	g.log.Info("closed", "window", c.winID, "who", emailHash(email), "outcome", c.why,
		"dur_ms", time.Since(start).Milliseconds(), "bytes_up", up, "bytes_down", down)
}

// pipe copies bytes both ways until either side ends, the window ends, the
// connection idles, or a ping goes unanswered. It returns the byte counts.
func (g *Gateway) pipe(c *conn, ws *websocket.Conn, tc net.Conn) (up, down int64) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ws.SetReadLimit(maxMessage)
	var (
		wg    sync.WaitGroup
		upN   atomic.Int64
		downN atomic.Int64
		last  atomic.Int64
	)
	last.Store(time.Now().UnixNano())
	touch := func() { last.Store(time.Now().UnixNano()) }

	wg.Add(4)
	go func() { // websocket -> upstream; streams, so a message is never buffered whole
		defer wg.Done()
		for {
			typ, rd, err := ws.Reader(ctx)
			if err != nil {
				code := websocket.CloseStatus(err)
				if code == -1 {
					code = websocket.StatusGoingAway
				}
				c.finish(code, "client_closed")
				return
			}
			if typ != websocket.MessageBinary {
				c.finish(websocket.StatusUnsupportedData, "text_frame")
				return
			}
			n, err := io.Copy(&countWriter{w: tc, n: &upN, touch: touch}, rd)
			_ = n
			if err != nil {
				if websocket.CloseStatus(err) != -1 || errors.Is(err, context.Canceled) {
					c.finish(websocket.StatusGoingAway, "client_closed")
				} else {
					c.finish(websocket.StatusGoingAway, "upstream_write")
				}
				return
			}
		}
	}()
	go func() { // upstream -> websocket; one write at a time, bounded buffer
		defer wg.Done()
		buf := make([]byte, copyBuf)
		for {
			n, err := tc.Read(buf)
			if n > 0 {
				wctx, wc := context.WithTimeout(ctx, g.cfg.WriteTimeout)
				werr := ws.Write(wctx, websocket.MessageBinary, buf[:n])
				wc()
				if werr != nil {
					c.finish(websocket.StatusGoingAway, "client_write")
					return
				}
				downN.Add(int64(n))
				touch()
			}
			if err != nil {
				c.finish(websocket.StatusNormalClosure, "upstream_closed")
				return
			}
		}
	}()
	go func() { // ping, because cloudflared sends none
		defer wg.Done()
		t := time.NewTicker(g.cfg.PingEvery)
		defer t.Stop()
		for {
			select {
			case <-c.done:
				return
			case <-t.C:
				pctx, pc := context.WithTimeout(ctx, g.cfg.PingTimeout)
				err := ws.Ping(pctx)
				pc()
				if err != nil {
					c.finish(websocket.StatusGoingAway, "ping_timeout")
					return
				}
			}
		}
	}()
	go func() { // byte-idle limit
		defer wg.Done()
		iv := g.cfg.IdleLimit / 4
		if iv < 5*time.Millisecond {
			iv = 5 * time.Millisecond
		}
		if iv > 30*time.Second {
			iv = 30 * time.Second
		}
		t := time.NewTicker(iv)
		defer t.Stop()
		for {
			select {
			case <-c.done:
				return
			case <-t.C:
				if time.Since(time.Unix(0, last.Load())) >= g.cfg.IdleLimit {
					c.finish(websocket.StatusGoingAway, "idle")
					return
				}
			}
		}
	}()

	<-c.done
	tc.Close()
	// The close frame goes out at once; waiting for the peer's reply is capped
	// at 1 s so a dead or stalled client cannot hold the slot.
	closed := make(chan struct{})
	go func() { _ = ws.Close(c.code, c.why); close(closed) }()
	select {
	case <-closed:
	case <-time.After(time.Second):
	}
	cancel()
	_ = ws.CloseNow()
	wg.Wait()
	return upN.Load(), downN.Load()
}

type countWriter struct {
	w     io.Writer
	n     *atomic.Int64
	touch func()
}

func (cw *countWriter) Write(p []byte) (int, error) {
	n, err := cw.w.Write(p)
	cw.n.Add(int64(n))
	if n > 0 {
		cw.touch()
	}
	return n, err
}
