// Command modulo-agent is the only Modulo process that talks to Docker. It
// claims jobs from the database and runs them.
package main

import (
	"context"
	"fmt"
	"github.com/ashis05/modulo/agent/internal/snapshot"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/ashis05/modulo/agent/internal/backup"
	"github.com/ashis05/modulo/agent/internal/cftool"
	"github.com/ashis05/modulo/agent/internal/cloudflare"
	"github.com/ashis05/modulo/agent/internal/config"
	"github.com/ashis05/modulo/agent/internal/cratemgr"
	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/agent/internal/dbaccess"
	"github.com/ashis05/modulo/agent/internal/dbbrowser"
	"github.com/ashis05/modulo/agent/internal/dbdump"
	"github.com/ashis05/modulo/agent/internal/dbmgr"
	"github.com/ashis05/modulo/agent/internal/deploy"
	"github.com/ashis05/modulo/agent/internal/deps"
	"github.com/ashis05/modulo/agent/internal/dockerx"
	"github.com/ashis05/modulo/agent/internal/github"
	"github.com/ashis05/modulo/agent/internal/handlers"
	"github.com/ashis05/modulo/agent/internal/keylock"
	"github.com/ashis05/modulo/agent/internal/logging"
	"github.com/ashis05/modulo/agent/internal/obs"
	"github.com/ashis05/modulo/agent/internal/obs/crashwatch"
	"github.com/ashis05/modulo/agent/internal/obs/platform"
	"github.com/ashis05/modulo/agent/internal/obs/query"
	"github.com/ashis05/modulo/agent/internal/obs/tail"
	"github.com/ashis05/modulo/agent/internal/prune"
	"github.com/ashis05/modulo/agent/internal/queue"
	"github.com/ashis05/modulo/agent/internal/releasectl"
	"github.com/ashis05/modulo/agent/internal/runtimenames"
	"github.com/ashis05/modulo/agent/internal/secrets"
	"github.com/jackc/pgx/v5/pgxpool"
)

// version is set at build time with -ldflags "-X main.version=<sha>".
var version = "dev"

func main() {
	if len(os.Args) > 1 && (os.Args[1] == "version" || os.Args[1] == "--version") {
		fmt.Fprintf(os.Stdout, "modulo-agent %s\n", version)
		return
	}
	// One-off operator tools. They load only what they need.
	if len(os.Args) > 1 && os.Args[1] == "tool" {
		os.Exit(cftool.Main(os.Args[2:], os.Stdout, os.Stderr))
	}
	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "modulo-agent: %v\n", err)
		os.Exit(1)
	}
}

func run() error {
	cfg, err := config.Load(config.OS())
	if err != nil {
		return fmt.Errorf("bad configuration:\n%w", err)
	}
	runtimenames.Set(cfg.Names) // unset settings keep the defaults
	log := logging.New(os.Stdout, cfg.LogLevel)
	slog.SetDefault(log)

	host, _ := os.Hostname()
	agentID := fmt.Sprintf("%s-%d", host, os.Getpid())
	log.Info("modulo-agent starting", append([]any{"version", version, "agent_id", agentID}, cfg.Summary()...)...)

	if !cfg.CloudflareConfigured() {
		log.Warn("Cloudflare is not configured: custom domain jobs will fail until the token file and CF_ZONE_ID are set")
	}
	if cfg.ObsHostLabel != "" && !query.SetHostLabel(cfg.ObsHostLabel) {
		return fmt.Errorf("OBS_HOST_LABEL: not an acceptable label value")
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	pool, err := connect(ctx, cfg, log)
	if err != nil {
		return err
	}
	defer pool.Close()
	defer keylock.Close(pool) // the lock connection, outside the pool

	gh, err := github.NewClient(cfg.GitHubAppID, cfg.GitHubAppPrivateKey.Value())
	if err != nil {
		return fmt.Errorf("GITHUB_APP_PRIVATE_KEY: %w", err)
	}
	dk, err := dockerx.New()
	if err != nil {
		return err
	}
	defer func() { _ = dk.Close() }()
	// One-shot helpers left by the last process have no owner: remove them
	// before any job can start one.
	func() {
		sctx, stop := context.WithTimeout(ctx, 30*time.Second)
		defer stop()
		if n, err := dk.SweepOneShots(sctx); err != nil {
			log.Warn("one-shot sweep failed", "removed", n)
		} else if n > 0 {
			log.Info("removed leftover one-shot containers", "count", n)
		}
	}()
	q := db.New(pool)
	// The database refuses custom domains on the platform domain (migration
	// 00021). It learns the domain here, before any job can run.
	if err := q.UpsertPlatformBaseDomain(ctx, cfg.AppDomain); err != nil {
		return fmt.Errorf("record APP_DOMAIN as the platform base domain: %w", err)
	}
	sec, err := secrets.Init(ctx, cfg.KeysDir, q, secrets.PoolCounter{Pool: pool}, log)
	if err != nil {
		return fmt.Errorf("agent keys: %w", err)
	}
	// The real Cloudflare client. Mode 1 jobs build it with the platform token
	// file's current content; Mode 2 jobs with an account's own opened token.
	handlers.PlatformCloudflare = cloudflare.NewFactory(cloudflare.Options{FallbackOrigin: cfg.CFFallbackOrigin})
	d := deps.Deps{Pool: pool, Q: q, Config: cfg, Log: log, BuildKitAddr: cfg.BuildKitAddr, GitHub: gh, Docker: dk, Secrets: sec}
	opt := queue.Options{AgentID: agentID, Version: version, MaxBuilds: cfg.MaxBuilds}
	backups := backup.New(d)          // system and project backups register their schedule sources on backups.Schedule
	dbdump.Recover(ctx, d)            // before any job runs: a dump left running by the last process is dead
	snapshot.Recover(ctx, d)          // likewise a snapshot left writing
	deploy.RecoverReleaseRuns(ctx, d) // likewise a release command run
	releasectl.Recover(ctx, d)        // likewise a rollback or restore, and the apps a restore stopped
	w := queue.New(pool, log, handlers.NewWith(d, backups), opt)

	backups.Schedule.Register(backups.SystemSource()) // daily 22:30 UTC
	// The backup_schedule system job requeues itself; this starts the chain if none is waiting.
	if err := backups.Schedule.Start(ctx); err != nil {
		log.Error("start backup schedule failed", "code", backup.CodeOf(err))
	}
	go prune.Schedule(ctx, d.Q, log)
	go deploy.ScheduleReconcile(ctx, d.Q, log, cfg.DeployGrace)
	go deploy.WatchContainerStarts(ctx, dk, cfg.TraefikContainer, func() { deploy.QueueReconcile(ctx, d.Q, log) }, log, deploy.WatchOptions{})

	// Managed database background loops.
	go dbmgr.StartUsage(ctx, d)
	go dbbrowser.StartSweeper(ctx, d)
	go dbdump.StartSweeper(ctx, d)   // expired dump downloads
	go snapshot.StartSweeper(ctx, d) // snapshot files and rows
	go dbbrowser.EnsureImage(ctx, d) // pull the helper image if an update changed DBQ_IMAGE and it is not here
	go dbaccess.StartReaper(ctx, d)  // desktop access

	// Crates: the Garage layout, then reconcile and usage on timers. Off, with
	// one log line, when GARAGE_ADMIN_URL or the token file is not set.
	cratemgr.Start(ctx, d)

	// Observability background loops.
	go obs.Sweep(ctx, d)
	go crashwatch.Start(ctx, d)
	go platform.Start(ctx, d)

	log.Info("agent ready")
	err = w.Run(ctx)
	// Live tails end themselves on SIGTERM; give them a moment to write their last
	// batch before the pool closes (returns at once when none is running).
	if !tail.WaitAll(5 * time.Second) {
		log.Warn("some live tails did not finish in time")
	}
	if err != nil {
		return err
	}
	log.Info("agent stopped")
	return nil
}

// connect opens the pool (8 connections; per-key advisory locks live on one
// more dedicated connection, see keylock; the LISTEN connection is separate)
// and pings with retry, since the database may still be starting.
func connect(ctx context.Context, cfg config.Config, log *slog.Logger) (*pgxpool.Pool, error) {
	pc, err := pgxpool.ParseConfig(cfg.DatabaseURL.Value())
	if err != nil {
		// pgx errors can echo the connection string; do not include it.
		return nil, fmt.Errorf("DATABASE_URL: cannot be parsed")
	}
	pc.MaxConns = 8
	pool, err := pgxpool.NewWithConfig(ctx, pc)
	if err != nil {
		return nil, fmt.Errorf("open database pool: %w", err)
	}
	wait := time.Second
	for attempt := 1; ; attempt++ {
		pingCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		err := pool.Ping(pingCtx)
		cancel()
		if err == nil {
			return pool, nil
		}
		if ctx.Err() != nil || attempt >= 30 {
			pool.Close()
			return nil, fmt.Errorf("database not reachable after %d tries: %w", attempt, err)
		}
		log.Warn("database not ready, retrying", "attempt", attempt, "err", err)
		select {
		case <-ctx.Done():
		case <-time.After(wait):
		}
		wait = min(wait*2, 10*time.Second)
	}
}
