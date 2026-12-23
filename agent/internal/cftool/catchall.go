package cftool

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/ashis05/modulo/agent/internal/cloudflare"
)

const (
	catchAllNow    = "http_status:404"
	catchAllTarget = "http://traefik:80"
)

type options struct {
	AccountID, TunnelID string
	Domain              string // the apps' base domain, "platform.test"
	Apply               bool
	BackupDir           string
	Restore             string
	Now                 func() time.Time
}

// backupFile is what --apply saves and --restore reads. It holds no secrets:
// an ingress list has hostnames, services and origin request settings only.
type backupFile struct {
	SavedAt   string                  `json:"saved_at"`
	AccountID string                  `json:"account_id"`
	TunnelID  string                  `json:"tunnel_id"`
	Version   int                     `json:"version"`
	Config    cloudflare.TunnelConfig `json:"config"`
}

// canon is a normal form of a configuration for equality: it ignores the
// version and key order, and keeps every other key and value.
func canon(c cloudflare.TunnelConfig) (string, error) {
	b, err := json.Marshal(c)
	if err != nil {
		return "", err
	}
	var v any
	if err := json.Unmarshal(b, &v); err != nil {
		return "", err
	}
	out, err := json.Marshal(v) // maps marshal with sorted keys
	return string(out), err
}

func pretty(c cloudflare.TunnelConfig) (string, error) {
	b, err := json.Marshal(c)
	if err != nil {
		return "", err
	}
	var v any
	if err := json.Unmarshal(b, &v); err != nil {
		return "", err
	}
	out, err := json.MarshalIndent(v, "", "  ")
	return string(out), err
}

// checkShape refuses any configuration that is not the layout this tool was
// written for: a final catch-all rule (no hostname, no path) that is the only
// rule without a hostname, with modulo, edge and the wildcard above it.
func checkShape(c cloudflare.TunnelConfig, domain string) error {
	n := len(c.Ingress)
	if n == 0 {
		return errors.New("the configuration has no ingress rules")
	}
	last := c.Ingress[n-1]
	if last.Hostname != "" || last.Path != "" {
		return errors.New("the final rule has a hostname or path, so there is no catch-all rule at the end")
	}
	for i, r := range c.Ingress[:n-1] {
		if r.Hostname == "" {
			return fmt.Errorf("rule %d has no hostname but is not last: it would shadow the rules below it", i+1)
		}
	}
	idx := map[string]int{}
	for i, r := range c.Ingress[:n-1] {
		if _, seen := idx[r.Hostname]; !seen {
			idx[r.Hostname] = i
		}
	}
	wild := "*." + domain
	wi, ok := idx[wild]
	if !ok {
		return fmt.Errorf("the %s rule is missing", wild)
	}
	for _, h := range []string{"modulo." + domain, "edge." + domain} {
		i, ok := idx[h]
		if !ok {
			return fmt.Errorf("the %s rule is missing", h)
		}
		if i > wi {
			return fmt.Errorf("the %s rule is below %s, which would shadow it", h, wild)
		}
	}
	return nil
}

// withCatchAll returns a copy of c whose final rule goes to Traefik. Only the
// service of that rule changes; every other rule and key is shared as is.
func withCatchAll(c cloudflare.TunnelConfig) cloudflare.TunnelConfig {
	next := c
	next.Ingress = append([]cloudflare.IngressRule(nil), c.Ingress...)
	next.Ingress[len(next.Ingress)-1].Service = catchAllTarget
	return next
}

func run(ctx context.Context, api cloudflare.API, o options, stdout, stderr io.Writer) int {
	cur, err := api.GetTunnelConfig(ctx, o.AccountID, o.TunnelID)
	if err != nil {
		fmt.Fprintf(stderr, "cannot read the tunnel configuration: %v\n", err)
		return 1
	}
	fmt.Fprintf(stdout, "Tunnel configuration (version %d), %d rules:\n", cur.Version, len(cur.Ingress))
	printRules(stdout, cur)

	var next cloudflare.TunnelConfig
	if o.Restore != "" {
		next, err = loadBackup(o)
		if err != nil {
			fmt.Fprintf(stderr, "refusing to restore: %v\n", err)
			return 1
		}
	} else {
		if err := checkShape(cur, o.Domain); err != nil {
			fmt.Fprintf(stderr, "refusing: unexpected configuration shape: %v\n", err)
			return 1
		}
		last := cur.Ingress[len(cur.Ingress)-1]
		switch last.Service {
		case catchAllTarget:
			fmt.Fprintln(stdout, "\nAlready done: the final rule already goes to "+catchAllTarget+". Nothing to change.")
			return 0
		case catchAllNow:
		default:
			fmt.Fprintf(stderr, "refusing: the final rule's service is %q, expected %q\n", last.Service, catchAllNow)
			return 1
		}
		next = withCatchAll(cur)
	}

	same, err := equal(cur, next)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	if same {
		fmt.Fprintln(stdout, "\nThe live configuration already matches. Nothing to change.")
		return 0
	}
	diff, err := diffConfigs(cur, next)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	fmt.Fprintf(stdout, "\nDiff (live -> new):\n%s\n", diff)

	if !o.Apply {
		fmt.Fprintln(stdout, "\nDRY RUN: nothing was changed. To make this change, run the same command with --apply.")
		return 0
	}
	return apply(ctx, api, o, cur, next, stdout, stderr)
}

func equal(a, b cloudflare.TunnelConfig) (bool, error) {
	ca, err := canon(a)
	if err != nil {
		return false, err
	}
	cb, err := canon(b)
	if err != nil {
		return false, err
	}
	return ca == cb, nil
}

func apply(ctx context.Context, api cloudflare.API, o options, cur, next cloudflare.TunnelConfig, stdout, stderr io.Writer) int {
	// 1. Back up what is live. No backup, no change.
	backup, err := saveBackup(o, cur)
	if err != nil {
		fmt.Fprintf(stderr, "refusing to go on: cannot write the backup: %v\nNothing was changed.\n", err)
		return 1
	}
	fmt.Fprintf(stdout, "\nBackup saved: %s\n", backup)

	// 2. The configuration must still be the one shown in the diff.
	again, err := api.GetTunnelConfig(ctx, o.AccountID, o.TunnelID)
	if err != nil {
		fmt.Fprintf(stderr, "cannot re-read the configuration: %v\nNothing was changed.\n", err)
		return 1
	}
	if same, err := equal(cur, again); err != nil || !same {
		fmt.Fprintln(stderr, "aborting: the configuration changed after the diff was made. Nothing was changed. Run the dry run again.")
		return 1
	}

	// 3. Write.
	if err := api.PutTunnelConfig(ctx, o.AccountID, o.TunnelID, next); err != nil {
		fmt.Fprintf(stderr, "the update failed: %v\n", err)
		rollbackIfChanged(ctx, api, o, cur, stdout, stderr)
		return 1
	}

	// 4. Verify.
	after, err := api.GetTunnelConfig(ctx, o.AccountID, o.TunnelID)
	if err == nil {
		var same bool
		if same, err = equal(after, next); err == nil && !same {
			err = errors.New("the live configuration is not what was written")
		}
	}
	if err != nil {
		fmt.Fprintf(stderr, "verification failed: %v\nRolling back to the backup.\n", err)
		if perr := api.PutTunnelConfig(ctx, o.AccountID, o.TunnelID, cur); perr != nil {
			fmt.Fprintf(stderr, "ROLLBACK FAILED: %v\nRestore by hand: modulo-agent tool tunnel-catchall --restore %s --apply\n", perr, backup)
		} else {
			fmt.Fprintln(stdout, "Rolled back to the backup.")
		}
		return 1
	}
	fmt.Fprintf(stdout, "Done and verified: the live configuration matches the intended one.\n")
	fmt.Fprintf(stdout, "To undo: modulo-agent tool tunnel-catchall --restore %s --apply\n", backup)
	return 0
}

// rollbackIfChanged runs after a failed PUT: if the live configuration is no
// longer the original, put the original back.
func rollbackIfChanged(ctx context.Context, api cloudflare.API, o options, cur cloudflare.TunnelConfig, stdout, stderr io.Writer) {
	now, err := api.GetTunnelConfig(ctx, o.AccountID, o.TunnelID)
	if err != nil {
		fmt.Fprintf(stderr, "cannot tell what is live now: %v\nCheck the tunnel, then use --restore with the backup if needed.\n", err)
		return
	}
	if same, _ := equal(now, cur); same {
		fmt.Fprintln(stdout, "The live configuration is unchanged.")
		return
	}
	if err := api.PutTunnelConfig(ctx, o.AccountID, o.TunnelID, cur); err != nil {
		fmt.Fprintf(stderr, "ROLLBACK FAILED: %v\nUse --restore with the backup.\n", err)
		return
	}
	fmt.Fprintln(stdout, "Rolled back to the backup.")
}

func saveBackup(o options, cur cloudflare.TunnelConfig) (string, error) {
	dir := o.BackupDir
	if dir == "" {
		dir = "/tmp"
	}
	now := o.Now().UTC()
	name := filepath.Join(dir, "catchall-backup-"+now.Format("20060102T150405Z")+".json")
	b, err := json.MarshalIndent(backupFile{
		SavedAt: now.Format(time.RFC3339), AccountID: o.AccountID, TunnelID: o.TunnelID,
		Version: cur.Version, Config: cur,
	}, "", "  ")
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	f, err := os.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return "", err
	}
	if _, err := f.Write(append(b, '\n')); err != nil {
		f.Close()
		return "", err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return "", err
	}
	if err := f.Close(); err != nil {
		return "", err
	}
	// Read it back: a backup that does not parse to the same config is no backup.
	back, err := readBackup(name)
	if err != nil {
		return "", fmt.Errorf("backup does not read back: %w", err)
	}
	if same, err := equal(back.Config, cur); err != nil || !same {
		return "", errors.New("backup does not read back to the same configuration")
	}
	return name, nil
}

func readBackup(path string) (backupFile, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return backupFile{}, err
	}
	var b backupFile
	if err := json.Unmarshal(raw, &b); err != nil {
		return backupFile{}, fmt.Errorf("not a valid backup file: %w", err)
	}
	return b, nil
}

func loadBackup(o options) (cloudflare.TunnelConfig, error) {
	b, err := readBackup(o.Restore)
	if err != nil {
		return cloudflare.TunnelConfig{}, err
	}
	if b.TunnelID != o.TunnelID || b.AccountID != o.AccountID {
		return cloudflare.TunnelConfig{}, errors.New("the backup is for a different tunnel or account")
	}
	if len(b.Config.Ingress) == 0 {
		return cloudflare.TunnelConfig{}, errors.New("the backup has no ingress rules")
	}
	last := b.Config.Ingress[len(b.Config.Ingress)-1]
	if last.Hostname != "" || last.Path != "" {
		return cloudflare.TunnelConfig{}, errors.New("the backup's final rule is not a catch-all")
	}
	return b.Config, nil
}

func printRules(w io.Writer, c cloudflare.TunnelConfig) {
	for i, r := range c.Ingress {
		host := r.Hostname
		if host == "" {
			host = "(catch-all)"
		}
		line := fmt.Sprintf("  %2d. %-32s -> %s", i+1, host, r.Service)
		if r.Path != "" {
			line += "  path=" + r.Path
		}
		if k := keysOf(r.OriginRequest); k != "" {
			line += "  originRequest[" + k + "]"
		}
		if len(r.Extra) > 0 {
			line += "  other[" + joinKeys(r.Extra) + "]"
		}
		fmt.Fprintln(w, line)
	}
	var extras []string
	if k := keysOf(c.OriginRequest); k != "" {
		extras = append(extras, "originRequest["+k+"]")
	}
	if len(c.WarpRouting) > 0 {
		extras = append(extras, "warp-routing")
	}
	if len(c.Extra) > 0 {
		extras = append(extras, "other["+joinKeys(c.Extra)+"]")
	}
	if len(extras) > 0 {
		fmt.Fprintf(w, "  top level keys kept as is: %s\n", strings.Join(extras, ", "))
	}
}

func keysOf(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var m map[string]json.RawMessage
	if json.Unmarshal(raw, &m) != nil {
		return "?"
	}
	return joinKeys(m)
}

func joinKeys(m map[string]json.RawMessage) string {
	ks := make([]string, 0, len(m))
	for k := range m {
		ks = append(ks, k)
	}
	sort.Strings(ks)
	return strings.Join(ks, ",")
}

// diffConfigs is a unified-style line diff of the two configurations as
// indented JSON with sorted keys, with 2 lines of context.
func diffConfigs(a, b cloudflare.TunnelConfig) (string, error) {
	pa, err := pretty(a)
	if err != nil {
		return "", err
	}
	pb, err := pretty(b)
	if err != nil {
		return "", err
	}
	return unifiedDiff(strings.Split(pa, "\n"), strings.Split(pb, "\n"), 2), nil
}

type edit struct {
	op   byte // ' ', '-', '+'
	text string
}

func unifiedDiff(a, b []string, context int) string {
	// longest common subsequence table
	n, m := len(a), len(b)
	lcs := make([][]int, n+1)
	for i := range lcs {
		lcs[i] = make([]int, m+1)
	}
	for i := n - 1; i >= 0; i-- {
		for j := m - 1; j >= 0; j-- {
			if a[i] == b[j] {
				lcs[i][j] = lcs[i+1][j+1] + 1
			} else {
				lcs[i][j] = max(lcs[i+1][j], lcs[i][j+1])
			}
		}
	}
	var es []edit
	i, j := 0, 0
	for i < n && j < m {
		switch {
		case a[i] == b[j]:
			es = append(es, edit{' ', a[i]})
			i++
			j++
		case lcs[i+1][j] >= lcs[i][j+1]:
			es = append(es, edit{'-', a[i]})
			i++
		default:
			es = append(es, edit{'+', b[j]})
			j++
		}
	}
	for ; i < n; i++ {
		es = append(es, edit{'-', a[i]})
	}
	for ; j < m; j++ {
		es = append(es, edit{'+', b[j]})
	}
	keep := make([]bool, len(es))
	for k, e := range es {
		if e.op == ' ' {
			continue
		}
		for d := -context; d <= context; d++ {
			if k+d >= 0 && k+d < len(es) {
				keep[k+d] = true
			}
		}
	}
	var out bytes.Buffer
	skipped := false
	for k, e := range es {
		if !keep[k] {
			skipped = true
			continue
		}
		if skipped {
			out.WriteString("  ...\n")
			skipped = false
		}
		fmt.Fprintf(&out, "%c %s\n", e.op, e.text)
	}
	return strings.TrimRight(out.String(), "\n")
}
