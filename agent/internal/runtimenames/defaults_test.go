package runtimenames_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ashis05/modulo/agent/internal/cfaccount"
	"github.com/ashis05/modulo/agent/internal/config"
	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/agent/internal/dbmgr"
	"github.com/ashis05/modulo/agent/internal/deploy"
	"github.com/ashis05/modulo/agent/internal/deps"
	"github.com/ashis05/modulo/agent/internal/dockerx"
	"github.com/ashis05/modulo/agent/internal/retention"
	"github.com/ashis05/modulo/agent/internal/routes"
	"github.com/ashis05/modulo/agent/internal/runtimenames"
	"github.com/ashis05/modulo/contracts"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
)

// An agent started with none of the naming settings uses the default
// names. These tests load the real config with only the required env,
// install what it produced (as main.go does) and compare with the default names,
// the golden Docker requests and the golden Traefik file, byte for byte.

// testKey returns a throwaway PEM private key, generated at run time so that no
// key is stored in the repository.
func testKey(t *testing.T) string {
	t.Helper()
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(k)}))
}

func loadDefaults(t *testing.T) config.Config {
	t.Helper()
	vars := map[string]string{
		"APP_DOMAIN":                  "platform.test",
		"DATABASE_URL":                "postgres://modulo:pw@db:5432/modulo",
		"GITHUB_APP_ID_FILE":          "/s/appid",
		"GITHUB_APP_PRIVATE_KEY_FILE": "/s/key",
		"BUILDKIT_ADDR":               "unix:///run/buildkit/buildkitd.sock",
		"REGISTRY_PUSH_HOST":          "registry:5000",
		"REGISTRY_PULL_HOST":          "127.0.0.1:5000",
		"REGISTRY_USER":               "modulo",
		"REGISTRY_PASSWORD_FILE":      "/s/regpw",
		"PANEL_BASE_URL":              "https://modulo.platform.test",
		"RAILPACK_BIN":                "/usr/local/bin/railpack",
		"WORK_DIR":                    "/work",
	}
	key := testKey(t)
	files := map[string]string{"/s/appid": "123", "/s/key": key, "/s/regpw": "pw"}
	e := config.Env{
		Getenv: func(k string) string { return vars[k] },
		ReadFile: func(p string) ([]byte, error) {
			if c, ok := files[p]; ok {
				return []byte(c), nil
			}
			return nil, os.ErrNotExist
		},
	}
	cfg, err := config.Load(e)
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	return cfg
}

func TestDefaultNames(t *testing.T) {
	cfg := loadDefaults(t)
	want := runtimenames.Names{
		ConnectNetwork: "modulo_connect", RegistryVolume: "modulo-registry", BuildKitVolume: "modulo-buildkit",
		GrantsVolume: "modulo-dbgate-grants", ConnectorPrefix: "modulo-cf-", AppPrefix: "modulo-", TunnelPrefix: "modulo-",
		DatabaseNamePrefix: "modulo", DatabaseRolePrefix: "modulo",
	}
	if cfg.Names != want || runtimenames.Defaults() != want {
		t.Fatalf("config names %+v, defaults %+v, want %+v", cfg.Names, runtimenames.Defaults(), want)
	}
	if cfg.TraefikContainer != "modulo-traefik-1" || cfg.DBContainer != "modulo-db-1" {
		t.Fatalf("containers %q %q", cfg.TraefikContainer, cfg.DBContainer)
	}
	runtimenames.Reset()
	t.Cleanup(runtimenames.Reset)
	runtimenames.Set(cfg.Names)

	id := uuid.MustParse("0198a3c4-1111-7222-8333-444455559abc")
	checks := map[string][2]string{
		"app container":    {deploy.ContainerName("hello", id), "modulo-hello-55559abc"},
		"probe":            {deploy.ProbeName(id), "modulo-probe-55559abc"},
		"connector":        {cfaccount.ConnectorName(id), "modulo-cf-0198a3c4"},
		"tunnel":           {cfaccount.TunnelName("demo"), "modulo-demo"},
		"connect network":  {dockerx.ConnectNetwork(), "modulo_connect"},
		"registry volume":  {retention.NewRunner(deps.Deps{}, nil).RegistryVolume, "modulo-registry"},
		"registry gc name": {retention.NewRunner(deps.Deps{}, nil).RegistryVolume + "-gc", "modulo-registry-gc"},
		"buildkit volume":  {runtimenames.Get().BuildKitVolume, "modulo-buildkit"},
		"grants volume":    {runtimenames.Get().GrantsVolume, "modulo-dbgate-grants"},
	}
	for what, c := range checks {
		if c[0] != c[1] {
			t.Errorf("%s = %q, want %q", what, c[0], c[1])
		}
	}
	// The connector spec is unchanged too.
	cs := dockerx.ConnectorSpec{Name: cfaccount.ConnectorName(id), Image: "x@sha256:" + strings.Repeat("a", 64), CfAccountID: id.String()}.Hardened()
	if cs.Network != "modulo_connect" || cs.Name != "modulo-cf-0198a3c4" {
		t.Errorf("connector spec network %q name %q", cs.Network, cs.Name)
	}
}

// The deploy package's golden Docker requests, rebuilt with the settings the
// real config produced.
func TestGoldenRequestsAndTraefikFileUnchanged(t *testing.T) {
	cfg := loadDefaults(t)
	runtimenames.Reset()
	t.Cleanup(runtimenames.Reset)
	runtimenames.Set(cfg.Names)

	for name, ro := range map[string]bool{"app_readonly": true, "app_writable": false} {
		d := deploy.Deployment{
			DeploymentID: uuid.MustParse("0198a3c4-1111-7222-8333-444455559abc"), AppID: uuid.MustParse("0198a3c4-2222-7222-8333-444455550001"),
			ProjectID: uuid.MustParse("0198a3c4-3333-7222-8333-444455550002"), AppSlug: "hello", ProjectSlug: "demo",
			ImageRef: "127.0.0.1:5000/demo/hello:abcdef1", Port: 8080, CpuMillis: 500, MemoryMb: 256, ReadOnlyRootfs: ro,
			HealthTimeoutSeconds: 60, SubnetIndex: pgtype.Int4{Int32: 3, Valid: true},
		}
		spec := deploy.BuildSpec(d, map[string]string{"A": "1", "SECRET_KEY": "not-printed"}, "1001:1001")
		cfgReq, hc, nc := dockerx.CreateRequest(spec, spec.AutoRemove, false)
		c := *cfgReq
		for i, e := range c.Env {
			k, _, _ := strings.Cut(e, "=")
			c.Env[i] = k + "=<value>"
		}
		got, err := json.MarshalIndent(map[string]any{"Config": c, "HostConfig": hc, "NetworkingConfig": nc}, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, '\n')
		want, err := os.ReadFile(filepath.Join("..", "deploy", "testdata", name+"_create_request.golden.json"))
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, want) {
			t.Errorf("%s: the Docker request differs from the golden file with the default settings", name)
		}
	}

	// The Traefik route file for the app container name the deploy job now builds is
	// byte-identical to the one written for the literal default name.
	dir := t.TempDir()
	w, err := routes.New(dir, "platform.test", "{app}-app.{zone}")
	if err != nil {
		t.Fatal(err)
	}
	id := uuid.MustParse("0198a3c4-1111-7222-8333-44440a1b2c3d")
	if err := w.Write(context.Background(), "hello", deploy.ContainerName("hello", id), 8080); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(filepath.Join(dir, "app-hello.yml"))
	dir2 := t.TempDir()
	w2, _ := routes.New(dir2, "platform.test", "{app}-app.{zone}")
	if err := w2.Write(context.Background(), "hello", "modulo-hello-0a1b2c3d", 8080); err != nil {
		t.Fatal(err)
	}
	want, _ := os.ReadFile(filepath.Join(dir2, "app-hello.yml"))
	if !bytes.Equal(got, want) || len(got) == 0 {
		t.Errorf("the Traefik file differs:\n%s\nwant\n%s", got, want)
	}
}

// With the default settings a database's role family, its scripts
// and its container spec are exactly the defaults, and a row with an empty
// role_prefix is the same as an explicit "modulo".
func TestDatabaseDefaultRolesAndSpecs(t *testing.T) {
	cfg := loadDefaults(t)
	runtimenames.Set(cfg.Names)
	t.Cleanup(runtimenames.Reset)
	n := runtimenames.Get()
	if n.DatabaseNamePrefix != "modulo" || n.DatabaseRolePrefix != "modulo" {
		t.Fatalf("database families %q %q", n.DatabaseNamePrefix, n.DatabaseRolePrefix)
	}
	for p, want := range map[string]string{"admin": "modulo_admin", "ro": "modulo_ro", "rw": "modulo_rw", "health": "modulo_health"} {
		if got := contracts.DatabaseRole("", p); got != want {
			t.Errorf("DatabaseRole(\"\", %s) = %s, want %s", p, got, want)
		}
		if contracts.DatabaseRole("modulo", p) != want {
			t.Errorf("DatabaseRole(Modulo, %s)", p)
		}
	}
	if dbmgr.PostgresInitScript("a", "b", "c") != dbmgr.PostgresInitScriptFor("modulo", "a", "b", "c") {
		t.Error("the Postgres init script differs between the default and an explicit Modulo")
	}
	for _, kind := range []string{"postgres", "redis"} {
		img, err := dbmgr.ImageFor(kind, map[string]string{"postgres": "18", "redis": "8"}[kind])
		if err != nil {
			t.Fatal(err)
		}
		row := db.Database{
			ID: uuid.MustParse("0198a3c4-1111-7222-8333-44440a1b2c3d"), Slug: "main", Kind: kind,
			ContainerName: pgtype.Text{String: "modulo-db-0a1b2c3d", Valid: true},
			VolumeName:    pgtype.Text{String: "modulo-dbdata-0a1b2c3d", Valid: true},
			MemoryMb:      256, CpuMillis: 500, DiskQuotaMb: 1024,
		}
		creds := dbmgr.Creds{PGThrowaway: "x", AdminHash: "a", AppHash: "b", RoHash: "c", RwHash: "d"}
		implicit, _ := json.Marshal(dbmgr.BuildSpec(row, img, creds))
		row.RolePrefix = "modulo"
		explicit, _ := json.Marshal(dbmgr.BuildSpec(row, img, creds))
		if !bytes.Equal(implicit, explicit) {
			t.Errorf("%s: a row without role_prefix and one with \"modulo\" build different specs", kind)
		}
		if !strings.Contains(string(implicit), "modulo_") {
			t.Errorf("%s: the default spec must name modulo_ roles only: %s", kind, implicit)
		}
	}
}
