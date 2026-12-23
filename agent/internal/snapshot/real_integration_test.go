//go:build integration

package snapshot

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"io"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/ashis05/modulo/agent/internal/dbmgr"
	"github.com/ashis05/modulo/agent/internal/dockerx"
	"github.com/ashis05/modulo/contracts"
)

func dockerCLI(t *testing.T, stdin string, args ...string) string {
	t.Helper()
	cmd := exec.Command("docker", args...)
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("docker %s: %v\n%s", args[0], err, out)
	}
	return strings.TrimSpace(string(out))
}

// A real pg_dump in the real helper, encrypted to disk, read back, and listed
// with pg_restore.
func TestRealPostgresSnapshotRestoresList(t *testing.T) {
	if _, err := exec.LookPath("docker"); err != nil {
		t.Skip("no docker")
	}
	img, err := dbmgr.ImageFor("postgres", "18")
	if err != nil {
		t.Fatal(err)
	}
	if exec.Command("docker", "image", "inspect", img.Ref).Run() != nil {
		t.Skipf("image %s is not on this machine", img.Ref)
	}
	dk, err := dockerx.New()
	if err != nil {
		t.Skip("docker client:", err)
	}
	t.Cleanup(func() { _ = dk.Close() })

	e := newEnv(t)
	e.d.Docker = dk
	e.m = NewWith(e.d, Config{Dir: e.dir, MaxBytes: 64 << 20, BudgetBytes: 1 << 30, Kept: 3, Deadline: 2 * time.Minute})
	e.m.Sem = make(chan struct{}, 1)
	if _, err := e.pool.Exec(context.Background(), `UPDATE databases SET image_ref=$2 WHERE id=$1`, e.dbid, img.Ref); err != nil {
		t.Fatal(err)
	}
	network := dockerx.NetworkName(e.proj.String())
	dockerCLI(t, "", "network", "create", network)
	t.Cleanup(func() { _ = exec.Command("docker", "network", "rm", network).Run() })

	var r [4]byte
	_, _ = rand.Read(r[:])
	name := "snap-pg-" + hex.EncodeToString(r[:])
	dockerCLI(t, "", "run", "-d", "--name", name, "--network", network, "--network-alias", "main-pg",
		"-e", "POSTGRES_USER=modulo_admin", "-e", "POSTGRES_PASSWORD=admin-pw", "-e", "POSTGRES_DB=app", img.Ref)
	t.Cleanup(func() { _ = exec.Command("docker", "rm", "-f", "-v", name).Run() })
	deadline := time.Now().Add(60 * time.Second)
	for {
		out, err := exec.Command("docker", "exec", name, "psql", "-h", "127.0.0.1", "-U", "modulo_admin", "-d", "postgres", "-Atc", "select 1").CombinedOutput()
		if err == nil && strings.TrimSpace(string(out)) == "1" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("postgres did not start: %s", out)
		}
		time.Sleep(500 * time.Millisecond)
	}
	psql := func(user, pw, sql string) string {
		return dockerCLI(t, sql, "exec", "-i", "-e", "PGPASSWORD="+pw, name, "psql", "-h", "127.0.0.1", "-U", user, "-d", "app", "-v", "ON_ERROR_STOP=1", "-qAt")
	}
	psql("modulo_admin", "admin-pw", "CREATE ROLE app LOGIN PASSWORD '"+dbPassword+"'; ALTER DATABASE app OWNER TO app;")
	psql("app", dbPassword, `CREATE TABLE customers (id serial PRIMARY KEY, name text);
INSERT INTO customers (name) SELECT 'cust ' || g FROM generate_series(1, 2000) g;
CREATE TABLE filler (id serial, pad text);
INSERT INTO filler (pad) SELECT md5(random()::text) FROM generate_series(1, 5000);`)

	res, err := e.m.Take(context.Background(), Request{DatabaseID: e.dbid, AppID: e.app, Kind: contracts.SnapshotPreRelease})
	if err != nil || !res.Ready() {
		t.Fatalf("take: %+v %v", res, err)
	}
	t.Logf("snapshot: %d plain bytes, %d encrypted", res.PlainBytes, res.Bytes)
	o, err := e.m.Open(context.Background(), res.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer o.Reader.Close()
	if o.PgMajor != 18 {
		t.Fatalf("pg major %d", o.PgMajor)
	}
	// pg_restore --list reads a custom archive from stdin.
	list := dockerCLIReader(t, o.Reader, "run", "--rm", "-i", img.Ref, "pg_restore", "--list")
	for _, want := range []string{"TABLE DATA public customers", "TABLE DATA public filler"} {
		if !strings.Contains(list, want) {
			t.Fatalf("pg_restore --list lacks %q:\n%s", want, list)
		}
	}
	if out := dockerCLI(t, "", "ps", "-a", "-q", "--filter", "label=modulo.dump=1"); out != "" {
		t.Fatalf("a dump helper is still there: %s", out)
	}
	// The cap on a real dump: a tiny cap skips and leaves nothing behind.
	e.m.cfg.MaxBytes = 2048
	r2, err := e.m.Take(context.Background(), Request{DatabaseID: e.dbid, AppID: e.app, Kind: contracts.SnapshotPreRelease})
	if err != nil || r2.Skip != SkipTooLarge {
		t.Fatalf("cap: %+v %v", r2, err)
	}
	if n := len(e.files()); n != 1 {
		t.Fatalf("files: %v", e.files())
	}
	if out := dockerCLI(t, "", "ps", "-a", "-q", "--filter", "label=modulo.dump=1"); out != "" {
		t.Fatalf("a dump helper survived the cap: %s", out)
	}
}

func dockerCLIReader(t *testing.T, in io.Reader, args ...string) string {
	t.Helper()
	cmd := exec.Command("docker", args...)
	cmd.Stdin = in
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("docker %s: %v\n%s", args[0], err, out)
	}
	return string(out)
}
