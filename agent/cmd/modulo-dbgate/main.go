// Command modulo-dbgate is the per-database gateway: a WebSocket to TCP
// bridge that checks the Cloudflare Access token and the open window before it
// dials the one fixed upstream. It lives only on proj_<id>.
//
// Env, all required: GATEWAY_HOST, UPSTREAM, ACCESS_ISSUER, ACCESS_AUD.
// It reads /grants/grants.json and /grants/certs.json (read-only mount) and
// holds no secret.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/ashis05/modulo/agent/internal/gateway"
)

var version = "dev"

const (
	listenAddr = ":8080"
	grantsDir  = "/grants"
)

func main() {
	if len(os.Args) > 1 && (os.Args[1] == "version" || os.Args[1] == "--version") {
		fmt.Printf("modulo-dbgate %s\n", version)
		return
	}
	log := slog.New(slog.NewTextHandler(os.Stdout, nil))
	if err := run(log); err != nil {
		log.Error("modulo-dbgate stopped", "err", err.Error())
		os.Exit(1)
	}
}

func run(log *slog.Logger) error {
	cfg := gateway.Config{
		Host:      os.Getenv("GATEWAY_HOST"),
		Upstream:  os.Getenv("UPSTREAM"),
		Issuer:    os.Getenv("ACCESS_ISSUER"),
		Audience:  os.Getenv("ACCESS_AUD"),
		GrantsDir: grantsDir,
	}
	if err := cfg.Validate(); err != nil {
		return fmt.Errorf("config: %w", err)
	}
	g := gateway.NewAccess(cfg, log)
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	go g.Run(ctx)

	srv := &http.Server{
		Addr:              listenAddr,
		Handler:           g.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       30 * time.Second,
		MaxHeaderBytes:    64 << 10,
	}
	ln, err := net.Listen("tcp", listenAddr)
	if err != nil {
		return err
	}
	// A hard cap on open TCP connections, so app code in the same project that
	// opens connections without a token cannot exhaust the 32 MB container.
	ln = &limitListener{Listener: ln, slots: make(chan struct{}, maxOpenConns)}
	errc := make(chan error, 1)
	go func() { errc <- srv.Serve(ln) }()
	log.Info("modulo-dbgate up", "version", version, "host", cfg.Host)
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
		sctx, c := context.WithTimeout(context.Background(), 5*time.Second)
		defer c()
		if err := srv.Shutdown(sctx); err != nil && !errors.Is(err, context.DeadlineExceeded) {
			return err
		}
		return nil
	}
}

// maxOpenConns is the most TCP connections the gateway holds at once (a window
// allows 5 bridged connections, so this leaves room for many windows and for
// handshakes still being refused).
const maxOpenConns = 128

// limitListener makes Accept wait while maxOpenConns connections are open.
type limitListener struct {
	net.Listener
	slots chan struct{}
}

func (l *limitListener) Accept() (net.Conn, error) {
	l.slots <- struct{}{}
	c, err := l.Listener.Accept()
	if err != nil {
		<-l.slots
		return nil, err
	}
	return &limitConn{Conn: c, release: func() { <-l.slots }}, nil
}

type limitConn struct {
	net.Conn
	once    sync.Once
	release func()
}

func (c *limitConn) Close() error {
	err := c.Conn.Close()
	c.once.Do(c.release)
	return err
}
