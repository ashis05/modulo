// Package cftool is the `modulo-agent tool` subcommand: one-off operator tools
// run with `docker exec`. It never loads the full
// agent configuration, so it works without a database.
package cftool

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/ashis05/modulo/agent/internal/cloudflare"
	"github.com/ashis05/modulo/agent/internal/config"
)

const usage = `usage: modulo-agent tool tunnel-catchall [--apply] [--backup-dir DIR] [--restore FILE]

  (no flags)         dry run: print the tunnel's rules and a diff; change nothing
  --apply            back up the current configuration, then make the change
  --backup-dir DIR   where the backup goes (default /tmp)
  --restore FILE     put a saved backup back (dry run unless --apply is also given)

Environment: CF_ACCOUNT_ID, CF_TUNNEL_ID, CF_TUNNEL_TOKEN_FILE.`

var (
	accountRe = regexp.MustCompile(`^[0-9a-f]{32}$`)
	tunnelRe  = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
)

// Main runs `modulo-agent tool <args...>` and returns the exit code.
func Main(args []string, stdout, stderr io.Writer) int {
	return mainWith(args, os.Getenv, os.ReadFile, stdout, stderr)
}

func mainWith(args []string, getenv func(string) string, readFile func(string) ([]byte, error), stdout, stderr io.Writer) int {
	if len(args) == 0 || args[0] != "tunnel-catchall" {
		fmt.Fprintln(stderr, usage)
		return 2
	}
	fs := flag.NewFlagSet("tunnel-catchall", flag.ContinueOnError)
	fs.SetOutput(stderr)
	apply := fs.Bool("apply", false, "make the change (default is a dry run)")
	backupDir := fs.String("backup-dir", "/tmp", "directory for the backup file")
	restore := fs.String("restore", "", "restore a saved backup file")
	if err := fs.Parse(args[1:]); err != nil {
		return 2
	}
	if fs.NArg() > 0 {
		fmt.Fprintln(stderr, usage)
		return 2
	}

	acct, tunnel := getenv("CF_ACCOUNT_ID"), getenv("CF_TUNNEL_ID")
	if !accountRe.MatchString(acct) {
		fmt.Fprintln(stderr, "CF_ACCOUNT_ID must be 32 lowercase hex characters")
		return 2
	}
	if !tunnelRe.MatchString(tunnel) {
		fmt.Fprintln(stderr, "CF_TUNNEL_ID must be a lowercase UUID")
		return 2
	}
	domain := strings.ToLower(strings.TrimSpace(getenv("APP_DOMAIN")))
	if domain == "" {
		fmt.Fprintln(stderr, "APP_DOMAIN is not set")
		return 2
	}
	path := getenv("CF_TUNNEL_TOKEN_FILE")
	if path == "" {
		fmt.Fprintln(stderr, "CF_TUNNEL_TOKEN_FILE is not set")
		return 2
	}
	token, err := config.ReadOptionalSecretFile(readFile, path)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 2
	}
	if !token.IsSet() {
		fmt.Fprintf(stderr, "no tunnel token: %s is missing or empty (create it during tunnel setup)\n", path)
		return 2
	}

	api := cloudflare.New(token, cloudflare.Options{})
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	return run(ctx, api, options{
		AccountID: acct, TunnelID: tunnel, Domain: domain,
		Apply: *apply, BackupDir: *backupDir, Restore: *restore, Now: time.Now,
	}, stdout, stderr)
}
