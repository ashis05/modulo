package config

import (
	"fmt"
	"io/fs"
	"log/slog"
	"strings"
	"testing"
	"time"
)

const testPEM = "-----BEGIN PRIVATE KEY-----\nMIIB\n-----END PRIVATE KEY-----\n"

func env(vars map[string]string, files map[string]string) Env {
	return Env{
		Getenv: func(k string) string { return vars[k] },
		ReadFile: func(p string) ([]byte, error) {
			if c, ok := files[p]; ok {
				return []byte(c), nil
			}
			return nil, fmt.Errorf("no such file")
		},
	}
}

func base() (map[string]string, map[string]string) {
	return map[string]string{
		"DATABASE_URL":                "postgres://u:s3cretpw@db:5432/modulo",
		"GITHUB_APP_ID_FILE":          "/s/appid",
		"GITHUB_APP_PRIVATE_KEY_FILE": "/s/key",
		"BUILDKIT_ADDR":               "unix:///run/buildkit/buildkitd.sock",
		"REGISTRY_PUSH_HOST":          "registry:5000",
		"REGISTRY_PULL_HOST":          "127.0.0.1:5000",
		"REGISTRY_USER":               "modulo",
		"REGISTRY_PASSWORD_FILE":      "/s/regpw",
		"APP_DOMAIN":                  "platform.test",
		"PANEL_BASE_URL":              "https://modulo.platform.test/",
		"RAILPACK_BIN":                "/usr/local/bin/railpack",
		"WORK_DIR":                    "/work",
	}, map[string]string{
		"/s/appid": "12345\n", "/s/key": testPEM, "/s/regpw": "hunter2-registry\n",
	}
}

func TestLoadDBUserAndNameFromURL(t *testing.T) {
	vars, files := base()
	vars["DATABASE_URL"] = "postgres://modulo@db:5432/modulo?sslmode=disable"
	c, err := Load(env(vars, files))
	if err != nil {
		t.Fatal(err)
	}
	if c.DBUser != "modulo" || c.DBName != "modulo" {
		t.Fatalf("db user/name %q %q", c.DBUser, c.DBName)
	}
}

func TestLoadDefaultsAndFiles(t *testing.T) {
	vars, files := base()
	c, err := Load(env(vars, files))
	if err != nil {
		t.Fatal(err)
	}
	if c.GitHubAppID != 12345 || c.RegistryPassword.Value() != "hunter2-registry" {
		t.Fatalf("file values not read/trimmed: %d %q", c.GitHubAppID, c.RegistryPassword.Value())
	}
	if c.MaxBuilds != 1 || c.BuildTimeout != 15*time.Minute || c.LogLevel != slog.LevelInfo || c.BuildCacheKeepGB != 12 {
		t.Fatalf("defaults wrong: %+v", c.Summary())
	}
	if c.MaxDeploys != 2 || c.AppDomain != "platform.test" || c.DeployGrace != 30*time.Second || c.DeployTimeout != 10*time.Minute ||
		c.TraefikRoutesDir != "/traefik-dynamic" || c.KeysDir != "/var/lib/modulo" || c.SecretsDir != "/run/secrets" || c.DBContainer != "modulo-db-1" || c.TraefikContainer != "modulo-traefik-1" {
		t.Fatalf("deploy defaults wrong: %+v", c.Summary())
	}
	if c.SnapshotDir != "/var/lib/modulo/snapshots" || c.SnapshotMaxBytes != 2<<30 || c.SnapshotBudgetBytes != 8<<30 {
		t.Fatalf("snapshot defaults wrong: %q %d %d", c.SnapshotDir, c.SnapshotMaxBytes, c.SnapshotBudgetBytes)
	}
	if c.PanelBaseURL != "https://modulo.platform.test" {
		t.Fatalf("trailing slash not trimmed: %q", c.PanelBaseURL)
	}
}

func TestFileWinsOverEnv(t *testing.T) {
	vars, files := base()
	vars["REGISTRY_PASSWORD"] = "from-env"
	c, err := Load(env(vars, files))
	if err != nil || c.RegistryPassword.Value() != "hunter2-registry" {
		t.Fatalf("file should win: %v %q", err, c.RegistryPassword.Value())
	}
}

func TestDatabaseURLWithPasswordFile(t *testing.T) {
	vars, files := base()
	vars["DATABASE_URL"] = "postgres://modulo@db:5432/modulo?sslmode=disable"
	vars["DATABASE_PASSWORD_FILE"] = "/s/dbpw"
	files["/s/dbpw"] = "p@ss/w:rd\r\n"
	c, err := Load(env(vars, files))
	if err != nil {
		t.Fatal(err)
	}
	want := "postgres://modulo:p%40ss%2Fw%3Ard@db:5432/modulo?sslmode=disable"
	if c.DatabaseURL.Value() != want {
		t.Fatalf("password not applied: %q", c.DatabaseURL.Value())
	}
}

func TestDatabaseFromParts(t *testing.T) {
	vars, files := base()
	delete(vars, "DATABASE_URL")
	vars["DATABASE_HOST"], vars["DATABASE_USER"], vars["DATABASE_NAME"] = "db", "modulo", "modulo"
	vars["DATABASE_PASSWORD_FILE"] = "/s/dbpw"
	files["/s/dbpw"] = "p@ss/word\n"
	c, err := Load(env(vars, files))
	if err != nil {
		t.Fatal(err)
	}
	if got := c.DatabaseURL.Value(); got != "postgres://modulo:p%40ss%2Fword@db:5432/modulo?sslmode=disable" {
		t.Fatalf("url = %q", got)
	}
}

func TestLoadErrorsNameTheVariableAndNeverLeakValues(t *testing.T) {
	tests := []struct {
		name    string
		mutate  func(v, f map[string]string)
		wantVar string
	}{
		{"no app domain", func(v, f map[string]string) { delete(v, "APP_DOMAIN") }, "APP_DOMAIN"},
		{"bad app domain", func(v, f map[string]string) { v["APP_DOMAIN"] = "not a domain" }, "APP_DOMAIN"},
		{"loki without host label", func(v, f map[string]string) { v["LOKI_URL"] = "http://loki:3100" }, "OBS_HOST_LABEL"},
		{"no database", func(v, f map[string]string) { delete(v, "DATABASE_URL") }, "DATABASE_URL"},
		{"bad database scheme", func(v, f map[string]string) { v["DATABASE_URL"] = "mysql://u:s3cretpw@h/x" }, "DATABASE_URL"},
		{"missing app id", func(v, f map[string]string) { delete(v, "GITHUB_APP_ID_FILE") }, "GITHUB_APP_ID"},
		{"app id not a number", func(v, f map[string]string) { f["/s/appid"] = "abc" }, "GITHUB_APP_ID"},
		{"unreadable key file", func(v, f map[string]string) { delete(f, "/s/key") }, "GITHUB_APP_PRIVATE_KEY_FILE"},
		{"key not PEM", func(v, f map[string]string) { f["/s/key"] = "not a pem" }, "GITHUB_APP_PRIVATE_KEY"},
		{"missing buildkit", func(v, f map[string]string) { delete(v, "BUILDKIT_ADDR") }, "BUILDKIT_ADDR"},
		{"bad buildkit scheme", func(v, f map[string]string) { v["BUILDKIT_ADDR"] = "/run/x.sock" }, "BUILDKIT_ADDR"},
		{"missing registry password", func(v, f map[string]string) { delete(v, "REGISTRY_PASSWORD_FILE") }, "REGISTRY_PASSWORD"},
		{"bad panel url", func(v, f map[string]string) { v["PANEL_BASE_URL"] = "modulo" }, "PANEL_BASE_URL"},
		{"missing work dir", func(v, f map[string]string) { delete(v, "WORK_DIR") }, "WORK_DIR"},
		{"max builds zero", func(v, f map[string]string) { v["MAX_BUILDS"] = "0" }, "MAX_BUILDS"},
		{"bad timeout", func(v, f map[string]string) { v["BUILD_TIMEOUT"] = "soon" }, "BUILD_TIMEOUT"},
		{"bad log level", func(v, f map[string]string) { v["LOG_LEVEL"] = "loud" }, "LOG_LEVEL"},
		{"max deploys zero", func(v, f map[string]string) { v["MAX_DEPLOYS"] = "0" }, "MAX_DEPLOYS"},
		{"bad deploy timeout", func(v, f map[string]string) { v["DEPLOY_TIMEOUT"] = "never" }, "DEPLOY_TIMEOUT"},
		{"bad deploy grace", func(v, f map[string]string) { v["DEPLOY_GRACE"] = "soon" }, "DEPLOY_GRACE"},
		{"snapshot dir relative", func(v, f map[string]string) { v["SNAPSHOT_DIR"] = "snaps" }, "SNAPSHOT_DIR"},
		{"snapshot dir with dotdot", func(v, f map[string]string) { v["SNAPSHOT_DIR"] = "/var/lib/modulo/../../etc" }, "SNAPSHOT_DIR"},
		{"snapshot dir is root", func(v, f map[string]string) { v["SNAPSHOT_DIR"] = "/" }, "SNAPSHOT_DIR"},
		{"snapshot cap tiny", func(v, f map[string]string) { v["SNAPSHOT_MAX_BYTES"] = "10" }, "SNAPSHOT_MAX_BYTES"},
		{"snapshot budget under cap", func(v, f map[string]string) {
			v["SNAPSHOT_MAX_BYTES"] = "4294967296"
			v["SNAPSHOT_BUDGET_BYTES"] = "2147483648"
		}, "SNAPSHOT_BUDGET_BYTES"},
		{"bad cache size", func(v, f map[string]string) { v["BUILDCACHE_KEEP_GB"] = "-1" }, "BUILDCACHE_KEEP_GB"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			vars, files := base()
			tt.mutate(vars, files)
			_, err := Load(env(vars, files))
			if err == nil {
				t.Fatal("want an error")
			}
			if !strings.Contains(err.Error(), tt.wantVar) {
				t.Fatalf("error %q does not name %s", err, tt.wantVar)
			}
			for _, secret := range []string{"s3cretpw", "hunter2-registry", "MIIB"} {
				if strings.Contains(err.Error(), secret) {
					t.Fatalf("error leaks a secret value: %q", err)
				}
			}
		})
	}
}

func TestSecretNeverPrints(t *testing.T) {
	s := NewSecret("topsecret")
	for _, out := range []string{fmt.Sprint(s), fmt.Sprintf("%v %+v %#v %s", s, s, s, s)} {
		if strings.Contains(out, "topsecret") {
			t.Fatalf("leaked: %q", out)
		}
	}
	vars, files := base()
	c, _ := Load(env(vars, files))
	if out := fmt.Sprintf("%+v %#v", c, c); strings.Contains(out, "s3cretpw") || strings.Contains(out, "hunter2") || strings.Contains(out, "MIIB") {
		t.Fatalf("Config prints a secret: %s", out)
	}
}

func TestCloudflareOptional(t *testing.T) {
	vars, files := base()
	// Token file configured but not created yet: startup must still work.
	vars["CF_API_TOKEN_FILE"] = "/s/cf-api-token"
	e := env(vars, files)
	e.ReadFile = func(p string) ([]byte, error) {
		if p == "/s/cf-api-token" {
			return nil, fmt.Errorf("open %s: %w", p, fs.ErrNotExist)
		}
		return env(vars, files).ReadFile(p)
	}
	c, err := Load(e)
	if err != nil {
		t.Fatalf("a missing Cloudflare token file must not stop startup: %v", err)
	}
	if c.CFAPIToken.IsSet() || c.CloudflareConfigured() {
		t.Fatal("token must be unset")
	}
	if c.CFFallbackOrigin != "edge.platform.test" {
		t.Fatalf("fallback origin = %q", c.CFFallbackOrigin)
	}
	// Unset variables altogether.
	delete(vars, "CF_API_TOKEN_FILE")
	if _, err := Load(env(vars, files)); err != nil {
		t.Fatal(err)
	}
}

func TestCloudflareConfigured(t *testing.T) {
	vars, files := base()
	vars["CF_API_TOKEN_FILE"] = "/s/cf"
	vars["CF_ZONE_ID"] = strings.Repeat("a", 32)
	vars["CF_ACCOUNT_ID"] = strings.Repeat("b", 32)
	vars["CF_TUNNEL_ID"] = "01234567-89ab-cdef-0123-456789abcdef"
	vars["CONNECTOR_IMAGE"] = "cloudflare/cloudflared@sha256:" + strings.Repeat("c", 64)
	files["/s/cf"] = "tok-very-secret\n"
	c, err := Load(env(vars, files))
	if err != nil {
		t.Fatal(err)
	}
	if !c.CloudflareConfigured() || c.CFAPIToken.Value() != "tok-very-secret" {
		t.Fatal("expected configured with a trimmed token")
	}
	if got := fmt.Sprintf("%v %+v", c.Summary(), c); strings.Contains(got, "tok-very-secret") {
		t.Fatal("token leaked into output")
	}
}

func TestCloudflareBadValues(t *testing.T) {
	for name, v := range map[string]string{
		"CF_ZONE_ID": "nothex", "CF_ACCOUNT_ID": "XYZ", "CF_TUNNEL_ID": "abc",
		"CONNECTOR_IMAGE": "cloudflare/cloudflared:latest",
	} {
		vars, files := base()
		vars[name] = v
		if _, err := Load(env(vars, files)); err == nil || !strings.Contains(err.Error(), name) {
			t.Errorf("%s=%q: err = %v", name, v, err)
		}
	}
}

func TestDatabaseConfigOptionalAndValidated(t *testing.T) {
	vars, files := base()
	c, err := Load(env(vars, files))
	if err != nil {
		t.Fatal(err)
	}
	if c.DBQImage != "" || c.DBGateConfigured() || c.DBGateHostSuffix != c.AppDomain {
		t.Fatalf("defaults: %+v", c)
	}
	vars["DBQ_IMAGE"] = "ghcr.io/ashis05/modulo-dbq@sha256:" + strings.Repeat("d", 64)
	vars["DBGATE_IMAGE"] = "ghcr.io/ashis05/modulo-dbgate@sha256:" + strings.Repeat("e", 64)
	vars["ACCESS_TEAM_DOMAIN"] = "myteam.cloudflareaccess.com"
	vars["ACCESS_AUD"] = strings.Repeat("f", 64)
	c, err = Load(env(vars, files))
	if err != nil || c.DBQImage == "" || !c.DBGateConfigured() {
		t.Fatalf("configured: %v %+v", err, c)
	}
	for name, v := range map[string]string{
		"DBQ_IMAGE": "ghcr.io/ashis05/modulo-dbq:latest", "DBGATE_IMAGE": "x:latest",
		"ACCESS_TEAM_DOMAIN": "not a host", "ACCESS_AUD": "short", "DBGATE_HOST_SUFFIX": "nodot",
	} {
		vars, files := base()
		vars[name] = v
		if _, err := Load(env(vars, files)); err == nil || !strings.Contains(err.Error(), name) {
			t.Errorf("%s=%q: err = %v", name, v, err)
		}
	}
}

func TestAppHostTemplate(t *testing.T) {
	vars, files := base()
	c, err := Load(env(vars, files))
	if err != nil || c.AppHostTemplate != "{app}-app.{zone}" {
		t.Fatalf("default: %v %q", err, c.AppHostTemplate)
	}
	vars["APP_HOST_TEMPLATE"] = " {app}.{zone} "
	c, err = Load(env(vars, files))
	if err != nil || c.AppHostTemplate != "{app}.{zone}" {
		t.Fatalf("override: %v %q", err, c.AppHostTemplate)
	}
	for _, bad := range []string{"{app}.apps.{zone}", "{app}-app.example.com", "{app}{app}.{zone}", "app.{zone}", "{app}_x.{zone}"} {
		vars["APP_HOST_TEMPLATE"] = bad
		if _, err := Load(env(vars, files)); err == nil || !strings.Contains(err.Error(), "APP_HOST_TEMPLATE") {
			t.Errorf("%q should stop the agent naming APP_HOST_TEMPLATE, got %v", bad, err)
		}
	}
}

// The derived Docker names have defaults and can be overridden with
// plain Docker names only.
func TestRuntimeNamesDefaultsAndOverrides(t *testing.T) {
	vars, files := base()
	c, err := Load(env(vars, files))
	if err != nil {
		t.Fatal(err)
	}
	if c.Names.ConnectNetwork != "modulo_connect" || c.Names.RegistryVolume != "modulo-registry" || c.Names.BuildKitVolume != "modulo-buildkit" ||
		c.Names.GrantsVolume != "modulo-dbgate-grants" || c.Names.ConnectorPrefix != "modulo-cf-" || c.Names.AppPrefix != "modulo-" ||
		c.Names.TunnelPrefix != "modulo-" || c.Names.DatabaseNamePrefix != "modulo" || c.Names.DatabaseRolePrefix != "modulo" {
		t.Fatalf("defaults changed: %+v", c.Names)
	}
	vars["CONNECT_NETWORK"] = "acme_connect"
	vars["REGISTRY_VOLUME"] = "acme-registry"
	vars["APP_CONTAINER_PREFIX"] = "acme-"
	vars["DATABASE_ROLE_PREFIX"] = "acme"
	c, err = Load(env(vars, files))
	if err != nil {
		t.Fatal(err)
	}
	if c.Names.ConnectNetwork != "acme_connect" || c.Names.RegistryVolume != "acme-registry" || c.Names.AppPrefix != "acme-" || c.Names.DatabaseRolePrefix != "acme" {
		t.Fatalf("overrides not read: %+v", c.Names)
	}
	vars["CONNECT_NETWORK"] = "bad name; rm"
	if _, err := Load(env(vars, files)); err == nil || !strings.Contains(err.Error(), "CONNECT_NETWORK") {
		t.Fatalf("a bad network name was accepted: %v", err)
	}
}

func TestGarageConfig(t *testing.T) {
	vars, files := base()
	c, err := Load(env(vars, files))
	if err != nil {
		t.Fatal(err)
	}
	// Off by default; the S3 address and floor have defaults.
	if c.GarageAdminURL != "" || c.CratesConfigured() || c.GarageS3URL != "http://garage:3900" ||
		c.GarageDataVolume != "modulo-garage-data" || c.CratesFreeFloorGB != 15 {
		t.Fatalf("defaults: %+v", c)
	}
	vars["GARAGE_ADMIN_URL"] = "http://garage:3903/"
	vars["GARAGE_ADMIN_TOKEN_FILE"] = "/s/garage-token"
	vars["GARAGE_S3_URL"] = "https://s3.example.test"
	vars["GARAGE_DATA_VOLUME"] = "my-garage-data"
	vars["CRATES_FREE_FLOOR_GB"] = "20.5"
	// A missing token file is fine (crates stay off); the file's content is a secret.
	e := env(vars, files)
	inner := e.ReadFile
	e.ReadFile = func(p string) ([]byte, error) {
		if p == "/s/garage-token" {
			return nil, fs.ErrNotExist
		}
		return inner(p)
	}
	c, err = Load(e)
	if err != nil || c.CratesConfigured() || c.GarageAdminURL != "http://garage:3903" {
		t.Fatalf("no token file: %v %+v", err, c)
	}
	files["/s/garage-token"] = "tok-garage-0123\n"
	c, err = Load(env(vars, files))
	if err != nil || !c.CratesConfigured() || c.GarageAdminToken.Value() != "tok-garage-0123" ||
		c.GarageS3URL != "https://s3.example.test" || c.GarageDataVolume != "my-garage-data" || c.CratesFreeFloorGB != 20.5 {
		t.Fatalf("configured: %v %+v", err, c)
	}
	if fmt.Sprint(c.GarageAdminToken) != "[redacted]" || strings.Contains(fmt.Sprint(c.Summary()...), "tok-garage") {
		t.Fatal("the Garage token must never print")
	}
	for name, v := range map[string]string{
		"GARAGE_ADMIN_URL": "garage:3903", "GARAGE_S3_URL": "http://u:p@garage:3900",
		"GARAGE_DATA_VOLUME": "bad name!", "CRATES_FREE_FLOOR_GB": "-3",
	} {
		vars, files := base()
		vars[name] = v
		_, err := Load(env(vars, files))
		if err == nil || !strings.Contains(err.Error(), name) || strings.Contains(err.Error(), "u:p") {
			t.Errorf("%s=%q: err = %v", name, v, err)
		}
	}
	vars, files = base()
	vars["GARAGE_ADMIN_URL"] = "http://garage:3903/v2"
	if _, err := Load(env(vars, files)); err == nil {
		t.Error("a path in the admin URL was accepted")
	}
}
