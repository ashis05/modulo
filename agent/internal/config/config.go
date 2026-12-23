// Package config reads the agent's settings from the environment.
//
// Every secret has a _FILE variant (the file wins, read once, trailing
// newline trimmed). A bad or missing value stops startup with a message that
// names the variable and never prints a secret's value.
package config

import (
	"encoding/pem"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/ashis05/modulo/agent/internal/hostname"
	"github.com/ashis05/modulo/agent/internal/runtimenames"
	"github.com/ashis05/modulo/contracts"
)

// Secret holds a sensitive string. It prints as [redacted] however it is
// formatted or logged; call Value to get the real string.
type Secret struct{ v string }

// NewSecret wraps a string.
func NewSecret(v string) Secret { return Secret{v: v} }

// Value returns the secret. Use it only where the secret is needed.
func (s Secret) Value() string { return s.v }

// IsSet reports whether the secret is non-empty.
func (s Secret) IsSet() bool { return s.v != "" }

func (Secret) String() string               { return "[redacted]" }
func (Secret) GoString() string             { return "[redacted]" }
func (Secret) MarshalJSON() ([]byte, error) { return []byte(`"[redacted]"`), nil }
func (Secret) MarshalText() ([]byte, error) { return []byte("[redacted]"), nil }
func (Secret) LogValue() slog.Value         { return slog.StringValue("[redacted]") }

// Config is the parsed agent configuration.
type Config struct {
	DatabaseURL Secret // may contain a password

	GitHubAppID         int64
	GitHubAppPrivateKey Secret // PEM

	BuildKitAddr string
	// BackupMaxBytes caps one project backup's ciphertext (BACKUP_MAX_BYTES, default 20 GiB).
	BackupMaxBytes int64
	// Pre-release snapshots: the agent-only volume, the cap on one
	// snapshot's dump and the total budget of ready snapshots.
	SnapshotDir         string // SNAPSHOT_DIR, an absolute path without ".." (default /var/lib/modulo/snapshots)
	SnapshotMaxBytes    int64  // SNAPSHOT_MAX_BYTES, per snapshot, before encryption (default 2 GiB)
	SnapshotBudgetBytes int64  // SNAPSHOT_BUDGET_BYTES, all ready snapshots together (default 8 GiB, at least the per-snapshot cap)
	RegistryPushHost    string
	RegistryPullHost    string
	RegistryUser        string
	RegistryPassword    Secret
	PanelBaseURL        string
	RailpackBin         string
	WorkDir             string
	MaxBuilds           int
	BuildTimeout        time.Duration
	LogLevel            slog.Level
	BuildCacheKeepGB    float64

	// Deploys.
	TraefikRoutesDir string // where route files are written (a volume Traefik reads)
	KeysDir          string // the agent's keypair
	SecretsDir       string // the agent's own secret files (/run/secrets), read-only; backed up by the system backup
	DBUser           string // role and database name of the platform database, read from DATABASE_URL (the system backup's pg_dump uses them)
	DBName           string
	DBContainer      string        // Modulo's own Postgres container; the system backup runs pg_dump inside it
	TraefikContainer string        // container name connected to each project network
	MaxDeploys       int           // concurrent deploy jobs
	AppDomain        string        // the zone: apps are served under it
	AppHostTemplate  string        // APP_HOST_TEMPLATE, default {app}-app.{zone}; validated at load
	DeployTimeout    time.Duration // overall bound on one deploy or delete_app job (it holds the registry gate)
	DeployGrace      time.Duration // old container keeps running this long after cutover

	// Custom domains. All optional: with no token file the agent runs
	// normally and the Mode 1 jobs fail with ErrCloudflareNotConfigured.
	CFAPITokenFile    string // path of the platform token file (may not exist yet)
	CFAPIToken        Secret // its content at startup; unset when the file is missing or empty
	CFTunnelTokenFile string // path of the one-off Tunnel Edit token (used only by `modulo-agent tool`)
	CFZoneID          string // zone id of APP_DOMAIN (32 hex), for custom hostnames
	CFAccountID       string // account id that owns the tunnel (32 hex)
	CFTunnelID        string // the tunnel (UUID)
	CFFallbackOrigin  string // default edge.<APP_DOMAIN>
	ConnectorImage    string // cloudflared image, pinned by digest (Mode 2)

	// Managed databases. All optional; empty disables only that feature.
	DBQImage string // modulo-dbq (browser helper), pinned by digest; empty = the database browser reports "not configured"
	// Desktop access through Cloudflare Access.
	DBGateImage      string // modulo-dbgate (per-database gateway), pinned by digest
	AccessTeamDomain string // Cloudflare Access team domain, e.g. myteam.cloudflareaccess.com (not secret)
	AccessAUD        string // the Access application's AUD tag, 64 hex (not secret)
	DBGateHostSuffix string // gateway hosts are dbg-<10 hex>.<suffix>; default APP_DOMAIN

	// Observability. All optional; with LOKI_URL and PROMETHEUS_URL unset
	// the agent behaves exactly as before and history and metrics report "not configured".
	LokiURL           string // e.g. http://loki:3100 (http, one label host, no userinfo, no path)
	PrometheusURL     string // e.g. http://prometheus:9090
	MonitoringNetwork string // the network the agent joins at runtime to reach them; default monitoring_monitoring
	ObsHostLabel      string // value of the host="" label on every log line in Loki; required when LOKI_URL is set
	ObsSelfContainer  string // the agent's own container name or id for that join; empty = this container's hostname

	// Crates (Garage). All optional: an empty GARAGE_ADMIN_URL or no token file
	// disables crates (every crate job then fails with garage_unavailable).
	GarageAdminURL       string  // GARAGE_ADMIN_URL, e.g. http://garage:3903 (http(s), no user, no path)
	GarageAdminTokenFile string  // GARAGE_ADMIN_TOKEN_FILE
	GarageAdminToken     Secret  // its content at startup; unset when the file is missing or empty
	GarageS3URL          string  // GARAGE_S3_URL, default http://garage:3900: where the agent makes S3 calls
	GarageDataVolume     string  // GARAGE_DATA_VOLUME, disk accounting only
	CratesFreeFloorGB    float64 // CRATES_FREE_FLOOR_GB: crate_create is refused below this much free data space

	// The Docker names the agent derives itself. The defaults are the modulo-* names;
	// compose sets each one explicitly too.
	Names runtimenames.Names // CONNECT_NETWORK, REGISTRY_VOLUME, BUILDKIT_VOLUME, DBGATE_GRANTS_VOLUME, CONNECTOR_PREFIX, APP_CONTAINER_PREFIX, TUNNEL_PREFIX, DATABASE_NAME_PREFIX, DATABASE_ROLE_PREFIX
}

// ObsConfigured reports whether history or metrics can run at all.
func (c Config) ObsConfigured() bool { return c.LokiURL != "" || c.PrometheusURL != "" }

// CratesConfigured reports whether crates can run: Garage's admin URL and token are set.
func (c Config) CratesConfigured() bool { return c.GarageAdminURL != "" && c.GarageAdminToken.IsSet() }

// DBGateConfigured reports whether desktop access can run: the gateway
// image and both Cloudflare Access values are set. Without them only desktop
// access is off.
func (c Config) DBGateConfigured() bool {
	return c.DBGateImage != "" && c.AccessTeamDomain != "" && c.AccessAUD != ""
}

// ErrCloudflareNotConfigured is what a Mode 1 job reports when there is no
// platform token. It is permanent: retrying cannot help until the operator installs the token.
var ErrCloudflareNotConfigured = errors.New("Cloudflare is not configured")

// CloudflareConfigured reports whether Mode 1 can run: domains enabled and a token loaded.
func (c Config) CloudflareConfigured() bool {
	return c.CFAPIToken.IsSet() && c.CFZoneID != ""
}

// ReadOptionalSecretFile reads a secret file that may not exist yet. A missing
// or empty file is (Secret{}, nil); any other failure is an error that names
// the path and never the content. Callers use it to pick up a token installed
// after the agent started, without a restart.
func ReadOptionalSecretFile(read func(string) ([]byte, error), path string) (Secret, error) {
	if path == "" {
		return Secret{}, nil
	}
	b, err := read(path)
	if errors.Is(err, fs.ErrNotExist) {
		return Secret{}, nil
	}
	if err != nil {
		return Secret{}, fmt.Errorf("cannot read %s", path)
	}
	return Secret{v: strings.TrimRight(string(b), "\r\n")}, nil
}

var (
	hex32Re  = regexp.MustCompile(`^[0-9a-f]{32}$`)
	uuidRe   = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	digestRe = regexp.MustCompile(`@sha256:[0-9a-f]{64}$`)
	// accessTeamRe is a plain lowercase host name with at least one dot.
	accessTeamRe = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?(\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)+$`)
	accessAudRe  = regexp.MustCompile(`^[0-9a-f]{64}$`)
	// monitoringHostRe is one DNS label: no dots, so an IP address or a public name can't be set.
	monitoringHostRe = regexp.MustCompile(`^[a-z][a-z0-9-]{0,61}[a-z0-9]$`)
	hostLabelRe      = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,62}$`)
	familyRe         = regexp.MustCompile(`^[a-z][a-z0-9]{0,15}$`)
	dockerNameRe     = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,127}$`)
)

// Env is the environment lookup and file reader, so tests need no real
// environment.
type Env struct {
	Getenv   func(string) string
	ReadFile func(string) ([]byte, error)
}

// OS is the real process environment.
func OS() Env { return Env{Getenv: os.Getenv, ReadFile: os.ReadFile} }

// Load reads and validates everything. All problems are reported together.
func Load(e Env) (Config, error) {
	l := &loader{e: e}
	var c Config

	c.DatabaseURL = l.databaseURL()
	c.GitHubAppID = l.appID()
	c.GitHubAppPrivateKey = l.privateKey()

	c.BuildKitAddr = l.str("BUILDKIT_ADDR", "")
	if c.BuildKitAddr != "" && !strings.HasPrefix(c.BuildKitAddr, "unix://") && !strings.HasPrefix(c.BuildKitAddr, "tcp://") {
		l.fail("BUILDKIT_ADDR", "must start with unix:// or tcp://")
	}
	c.BackupMaxBytes = l.integer("BACKUP_MAX_BYTES", 20<<30, 1<<20, 1<<50)
	c.SnapshotDir = l.snapshotDir()
	c.SnapshotMaxBytes = l.integer("SNAPSHOT_MAX_BYTES", 2<<30, 1<<20, 1<<40)
	c.SnapshotBudgetBytes = l.integer("SNAPSHOT_BUDGET_BYTES", 8<<30, 1<<20, 1<<42)
	if c.SnapshotBudgetBytes < c.SnapshotMaxBytes {
		l.fail("SNAPSHOT_BUDGET_BYTES", "must be at least SNAPSHOT_MAX_BYTES")
	}
	c.RegistryPushHost = l.str("REGISTRY_PUSH_HOST", "")
	c.RegistryPullHost = l.str("REGISTRY_PULL_HOST", "")
	c.RegistryUser = l.str("REGISTRY_USER", "")
	c.RegistryPassword = l.secret("REGISTRY_PASSWORD", true)
	c.PanelBaseURL = strings.TrimRight(l.str("PANEL_BASE_URL", ""), "/")
	if c.PanelBaseURL != "" {
		if u, err := url.Parse(c.PanelBaseURL); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			l.fail("PANEL_BASE_URL", "must be an http(s) URL")
		}
	}
	c.RailpackBin = l.str("RAILPACK_BIN", "")
	c.WorkDir = l.str("WORK_DIR", "")

	c.MaxBuilds = int(l.integer("MAX_BUILDS", 1, 1, 64))
	c.BuildTimeout = l.duration("BUILD_TIMEOUT", 15*time.Minute)
	c.LogLevel = l.level("LOG_LEVEL", slog.LevelInfo)
	c.BuildCacheKeepGB = l.float("BUILDCACHE_KEEP_GB", 12)

	c.TraefikRoutesDir = l.str("TRAEFIK_ROUTES_DIR", "/traefik-dynamic")
	c.KeysDir = l.str("KEYS_DIR", "/var/lib/modulo")
	c.SecretsDir = l.str("SECRETS_DIR", "/run/secrets")
	c.DBContainer = l.str("MODULO_DB_CONTAINER", "modulo-db-1")
	if u, err := url.Parse(c.DatabaseURL.Value()); err == nil && u.User != nil {
		c.DBUser = u.User.Username()
		c.DBName = strings.TrimPrefix(u.Path, "/")
	}
	c.TraefikContainer = l.str("TRAEFIK_CONTAINER", "modulo-traefik-1")
	c.MaxDeploys = int(l.integer("MAX_DEPLOYS", 2, 1, 16))
	c.AppDomain = strings.ToLower(l.str("APP_DOMAIN", ""))
	if c.AppDomain != "" && !accessTeamRe.MatchString(c.AppDomain) {
		l.fail("APP_DOMAIN", "must be a domain name like example.com")
	}
	c.AppHostTemplate = strings.ToLower(strings.TrimSpace(l.str("APP_HOST_TEMPLATE", hostname.DefaultAppHostTemplate)))
	if _, err := hostname.ParseAppHostTemplate(c.AppHostTemplate); err != nil {
		l.fail("APP_HOST_TEMPLATE", err.Error())
	}
	c.DeployGrace = l.duration("DEPLOY_GRACE", 30*time.Second)
	c.DeployTimeout = l.duration("DEPLOY_TIMEOUT", 10*time.Minute)

	c.CFAPITokenFile = strings.TrimSpace(l.e.Getenv("CF_API_TOKEN_FILE"))
	c.CFTunnelTokenFile = strings.TrimSpace(l.e.Getenv("CF_TUNNEL_TOKEN_FILE"))
	if sec, err := ReadOptionalSecretFile(l.e.ReadFile, c.CFAPITokenFile); err != nil {
		l.fail("CF_API_TOKEN_FILE", err.Error())
	} else {
		c.CFAPIToken = sec
	}
	c.CFZoneID = l.optional("CF_ZONE_ID", hex32Re, "must be 32 lowercase hex characters")
	c.CFAccountID = l.optional("CF_ACCOUNT_ID", hex32Re, "must be 32 lowercase hex characters")
	c.CFTunnelID = l.optional("CF_TUNNEL_ID", uuidRe, "must be a lowercase UUID")
	c.CFFallbackOrigin = strings.ToLower(strings.TrimSpace(l.e.Getenv("CF_FALLBACK_ORIGIN")))
	if c.CFFallbackOrigin == "" {
		c.CFFallbackOrigin = "edge." + c.AppDomain
	}
	c.ConnectorImage = l.optional("CONNECTOR_IMAGE", digestRe, "must be pinned by digest (name@sha256:<64 hex>)")

	c.DBQImage = l.optional("DBQ_IMAGE", digestRe, "must be pinned by digest (name@sha256:<64 hex>)")
	c.DBGateImage = l.optional("DBGATE_IMAGE", digestRe, "must be pinned by digest (name@sha256:<64 hex>)")
	c.AccessTeamDomain = strings.ToLower(l.optional("ACCESS_TEAM_DOMAIN", accessTeamRe, "must be a host name like myteam.cloudflareaccess.com"))
	c.AccessAUD = strings.ToLower(l.optional("ACCESS_AUD", accessAudRe, "must be 64 hex characters"))
	c.DBGateHostSuffix = strings.ToLower(l.optional("DBGATE_HOST_SUFFIX", accessTeamRe, "must be a domain name"))
	if c.DBGateHostSuffix == "" {
		c.DBGateHostSuffix = c.AppDomain
	}

	c.LokiURL = l.monitoringURL("LOKI_URL")
	c.PrometheusURL = l.monitoringURL("PROMETHEUS_URL")
	c.MonitoringNetwork = strings.TrimSpace(l.e.Getenv("MONITORING_NETWORK"))
	if c.MonitoringNetwork == "" {
		c.MonitoringNetwork = "monitoring_monitoring"
	} else if !dockerNameRe.MatchString(c.MonitoringNetwork) {
		l.fail("MONITORING_NETWORK", "must be a Docker network name")
	}
	if c.LokiURL != "" {
		c.ObsHostLabel = l.str("OBS_HOST_LABEL", "")
		if c.ObsHostLabel != "" && !hostLabelRe.MatchString(c.ObsHostLabel) {
			l.fail("OBS_HOST_LABEL", "must be the host label your log shipper sets (letters, digits, _ . -)")
		}
	}
	c.ObsSelfContainer = l.optional("OBS_SELF_CONTAINER", dockerNameRe, "must be a Docker container name or id")

	c.GarageAdminURL = l.garageURL("GARAGE_ADMIN_URL", "")
	c.GarageS3URL = l.garageURL("GARAGE_S3_URL", "http://garage:3900")
	c.GarageAdminTokenFile = strings.TrimSpace(l.e.Getenv("GARAGE_ADMIN_TOKEN_FILE"))
	if sec, err := ReadOptionalSecretFile(l.e.ReadFile, c.GarageAdminTokenFile); err != nil {
		l.fail("GARAGE_ADMIN_TOKEN_FILE", err.Error())
	} else {
		c.GarageAdminToken = sec
	}
	c.GarageDataVolume = l.nameOr("GARAGE_DATA_VOLUME", "modulo-garage-data")
	c.CratesFreeFloorGB = l.float("CRATES_FREE_FLOOR_GB", contracts.CrateFreeFloorGBDefault)

	d := runtimenames.Defaults()
	c.Names = runtimenames.Names{
		ConnectNetwork:  l.nameOr("CONNECT_NETWORK", d.ConnectNetwork),
		RegistryVolume:  l.nameOr("REGISTRY_VOLUME", d.RegistryVolume),
		BuildKitVolume:  l.nameOr("BUILDKIT_VOLUME", d.BuildKitVolume),
		GrantsVolume:    l.nameOr("DBGATE_GRANTS_VOLUME", d.GrantsVolume),
		ConnectorPrefix: l.nameOr("CONNECTOR_PREFIX", d.ConnectorPrefix),
		AppPrefix:       l.nameOr("APP_CONTAINER_PREFIX", d.AppPrefix),
		TunnelPrefix:    l.nameOr("TUNNEL_PREFIX", d.TunnelPrefix),

		DatabaseNamePrefix: l.familyOr("DATABASE_NAME_PREFIX", d.DatabaseNamePrefix),
		DatabaseRolePrefix: l.familyOr("DATABASE_ROLE_PREFIX", d.DatabaseRolePrefix),
	}

	if len(l.errs) > 0 {
		return Config{}, errors.Join(l.errs...)
	}
	return c, nil
}

// nameOr reads a Docker name or name prefix: the default when unset, else it
// must be a plain Docker name (letters, digits, _ . -).
func (l *loader) nameOr(name, def string) string {
	v := strings.TrimSpace(l.e.Getenv(name))
	if v == "" {
		return def
	}
	if !dockerNameRe.MatchString(v) {
		l.fail(name, "must be a Docker name or name prefix (letters, digits, _ . -)")
		return def
	}
	return v
}

// familyOr reads a database name or role family: lowercase letters and digits,
// at most 16, starting with a letter (the same rule the SQL CHECKs and triggers apply).
func (l *loader) familyOr(name, def string) string {
	v := strings.TrimSpace(l.e.Getenv(name))
	if v == "" {
		return def
	}
	if !familyRe.MatchString(v) {
		l.fail(name, "must be lowercase letters and digits, starting with a letter, at most 16 (for example modulo)")
		return def
	}
	return v
}

// garageURL reads a Garage address: http(s), a host, no user, no path, query or
// fragment. Empty is the default (for the admin URL that means crates are off).
func (l *loader) garageURL(name, def string) string {
	v := strings.TrimRight(strings.TrimSpace(l.e.Getenv(name)), "/")
	if v == "" {
		return def
	}
	u, err := url.Parse(v)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil || u.Host == "" || u.Path != "" || u.RawQuery != "" || u.Fragment != "" || u.Opaque != "" {
		l.fail(name, "must look like http://garage:3903 (http or https, no user, no path)")
		return def
	}
	return v
}

// monitoringURL reads a Loki or Prometheus URL. Empty is fine (the feature is
// off). A set value must be plain http to one host label (loki, prometheus), no
// userinfo, no path, query or fragment: the agent joins the monitoring network
// by Docker's service-name alias and must never be pointed at an arbitrary host.
func (l *loader) monitoringURL(name string) string {
	v := strings.TrimRight(strings.TrimSpace(l.e.Getenv(name)), "/")
	if v == "" {
		return ""
	}
	u, err := url.Parse(v)
	if err != nil || u.Scheme != "http" || u.User != nil || u.Host == "" || u.Path != "" || u.RawQuery != "" || u.Fragment != "" || u.Opaque != "" {
		l.fail(name, "must look like http://loki:3100 (http, no user, no path)")
		return ""
	}
	if !monitoringHostRe.MatchString(u.Hostname()) {
		l.fail(name, "host must be one name without dots, such as loki or prometheus")
		return ""
	}
	if p := u.Port(); p != "" {
		if n, err := strconv.Atoi(p); err != nil || n < 1 || n > 65535 {
			l.fail(name, "port must be a port number")
			return ""
		}
	}
	return v
}

// Summary lists the non-secret settings for the startup log line.
func (c Config) Summary() []any {
	return []any{
		slog.Int64("github_app_id", c.GitHubAppID),
		slog.String("buildkit_addr", c.BuildKitAddr),
		slog.String("registry_push_host", c.RegistryPushHost),
		slog.String("registry_pull_host", c.RegistryPullHost),
		slog.String("registry_user", c.RegistryUser),
		slog.String("panel_base_url", c.PanelBaseURL),
		slog.String("railpack_bin", c.RailpackBin),
		slog.String("work_dir", c.WorkDir),
		slog.Int("max_builds", c.MaxBuilds),
		slog.Duration("build_timeout", c.BuildTimeout),
		slog.Duration("deploy_timeout", c.DeployTimeout),
		slog.String("log_level", c.LogLevel.String()),
		slog.Float64("buildcache_keep_gb", c.BuildCacheKeepGB),
		slog.String("traefik_routes_dir", c.TraefikRoutesDir),
		slog.String("keys_dir", c.KeysDir),
		slog.String("snapshot_dir", c.SnapshotDir),
		slog.Int64("snapshot_max_bytes", c.SnapshotMaxBytes),
		slog.Int64("snapshot_budget_bytes", c.SnapshotBudgetBytes),
		slog.String("traefik_container", c.TraefikContainer),
		slog.Int("max_deploys", c.MaxDeploys),
		slog.String("app_domain", c.AppDomain),
		slog.String("app_host_template", c.AppHostTemplate),
		slog.Duration("deploy_grace", c.DeployGrace),
		slog.Bool("cloudflare_configured", c.CloudflareConfigured()),
		slog.String("cf_fallback_origin", c.CFFallbackOrigin),
		slog.Bool("connector_image_set", c.ConnectorImage != ""),
		slog.Bool("dbq_image_set", c.DBQImage != ""),
		slog.Bool("dbgate_configured", c.DBGateConfigured()),
		slog.Bool("crates_configured", c.CratesConfigured()),
		slog.String("garage_s3_url", c.GarageS3URL),
		slog.String("garage_data_volume", c.GarageDataVolume),
		slog.Float64("crates_free_floor_gb", c.CratesFreeFloorGB),
		slog.Bool("loki_set", c.LokiURL != ""),
		slog.Bool("prometheus_set", c.PrometheusURL != ""),
		slog.String("monitoring_network", c.MonitoringNetwork),
		slog.String("connect_network", c.Names.ConnectNetwork),
		slog.String("registry_volume", c.Names.RegistryVolume),
		slog.String("buildkit_volume", c.Names.BuildKitVolume),
		slog.String("dbgate_grants_volume", c.Names.GrantsVolume),
		slog.String("connector_prefix", c.Names.ConnectorPrefix),
		slog.String("app_container_prefix", c.Names.AppPrefix),
		slog.String("tunnel_prefix", c.Names.TunnelPrefix),
		slog.String("database_name_prefix", c.Names.DatabaseNamePrefix),
		slog.String("database_role_prefix", c.Names.DatabaseRolePrefix),
	}
}

type loader struct {
	e    Env
	errs []error
}

func (l *loader) fail(name, msg string) {
	l.errs = append(l.errs, fmt.Errorf("%s: %s", name, msg))
}

func (l *loader) str(name, def string) string {
	v := strings.TrimSpace(l.e.Getenv(name))
	if v == "" {
		v = def
	}
	if v == "" {
		l.fail(name, "required but not set")
	}
	return v
}

// snapshotDir reads SNAPSHOT_DIR: an absolute path with no ".." element and no
// NUL, so the stale-file sweeper can never be pointed outside where it was told.
func (l *loader) snapshotDir() string {
	v := l.str("SNAPSHOT_DIR", "/var/lib/modulo/snapshots")
	if !filepath.IsAbs(v) || strings.ContainsRune(v, 0) {
		l.fail("SNAPSHOT_DIR", "must be an absolute path")
		return v
	}
	for _, part := range strings.Split(v, "/") {
		if part == ".." {
			l.fail("SNAPSHOT_DIR", "must not contain ..")
			return v
		}
	}
	if filepath.Clean(v) == "/" {
		l.fail("SNAPSHOT_DIR", "must not be the filesystem root")
	}
	return filepath.Clean(v)
}

// optional reads a non-secret setting that may be empty; when set it must match re.
func (l *loader) optional(name string, re *regexp.Regexp, msg string) string {
	v := strings.TrimSpace(l.e.Getenv(name))
	if v != "" && !re.MatchString(v) {
		l.fail(name, msg)
		return ""
	}
	return v
}

// fileOrEnv returns the value of NAME_FILE (read once, trailing newline
// trimmed) or, failing that, NAME. found is false when neither is set.
func (l *loader) fileOrEnv(name string) (val string, found bool) {
	if path := strings.TrimSpace(l.e.Getenv(name + "_FILE")); path != "" {
		b, err := l.e.ReadFile(path)
		if err != nil {
			// The path is not a secret; the file content never appears here.
			l.fail(name+"_FILE", fmt.Sprintf("cannot read %s", path))
			return "", true
		}
		return strings.TrimRight(string(b), "\r\n"), true
	}
	if v := l.e.Getenv(name); v != "" {
		return v, true
	}
	return "", false
}

func (l *loader) secret(name string, required bool) Secret {
	v, ok := l.fileOrEnv(name)
	if !ok {
		if required {
			l.fail(name, "required: set "+name+"_FILE (or "+name+")")
		}
		return Secret{}
	}
	if v == "" && required {
		l.fail(name, "is empty")
	}
	return Secret{v: v}
}

func (l *loader) databaseURL() Secret {
	if v, ok := l.fileOrEnv("DATABASE_URL"); ok {
		if v == "" {
			return Secret{}
		}
		u, err := url.Parse(v)
		if err != nil || (u.Scheme != "postgres" && u.Scheme != "postgresql") || u.Host == "" {
			l.fail("DATABASE_URL", "must be a postgres:// URL")
			return Secret{v: v}
		}
		// A password file, when set, supplies the password (the URL carries
		// none, same as the panel and the migrate step).
		if strings.TrimSpace(l.e.Getenv("DATABASE_PASSWORD_FILE")) != "" {
			pw := l.secret("DATABASE_PASSWORD", true)
			if pw.IsSet() {
				name := ""
				if u.User != nil {
					name = u.User.Username()
				}
				u.User = url.UserPassword(name, pw.Value())
				return Secret{v: u.String()}
			}
		}
		return Secret{v: v}
	}
	host := strings.TrimSpace(l.e.Getenv("DATABASE_HOST"))
	user := strings.TrimSpace(l.e.Getenv("DATABASE_USER"))
	name := strings.TrimSpace(l.e.Getenv("DATABASE_NAME"))
	if host == "" && user == "" && name == "" {
		l.fail("DATABASE_URL", "required: set DATABASE_URL, or DATABASE_HOST, DATABASE_USER, DATABASE_NAME and DATABASE_PASSWORD_FILE")
		return Secret{}
	}
	for n, v := range map[string]string{"DATABASE_HOST": host, "DATABASE_USER": user, "DATABASE_NAME": name} {
		if v == "" {
			l.fail(n, "required when DATABASE_URL is not set")
		}
	}
	pw := l.secret("DATABASE_PASSWORD", true)
	port := strings.TrimSpace(l.e.Getenv("DATABASE_PORT"))
	if port == "" {
		port = "5432"
	}
	if p, err := strconv.Atoi(port); err != nil || p < 1 || p > 65535 {
		l.fail("DATABASE_PORT", "must be a port number")
	}
	ssl := strings.TrimSpace(l.e.Getenv("DATABASE_SSLMODE"))
	if ssl == "" {
		ssl = "disable"
	}
	u := url.URL{
		Scheme:   "postgres",
		User:     url.UserPassword(user, pw.Value()),
		Host:     host + ":" + port,
		Path:     "/" + name,
		RawQuery: "sslmode=" + url.QueryEscape(ssl),
	}
	return Secret{v: u.String()}
}

func (l *loader) appID() int64 {
	v, ok := l.fileOrEnv("GITHUB_APP_ID")
	if !ok {
		l.fail("GITHUB_APP_ID", "required: set GITHUB_APP_ID_FILE (or GITHUB_APP_ID)")
		return 0
	}
	id, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
	if err != nil || id <= 0 {
		l.fail("GITHUB_APP_ID", "must be a positive number")
		return 0
	}
	return id
}

func (l *loader) privateKey() Secret {
	// The file holds the PEM itself. GITHUB_APP_PRIVATE_KEY_FILE is the
	// documented way; the value variant exists for local runs.
	v, ok := l.fileOrEnv("GITHUB_APP_PRIVATE_KEY")
	if !ok {
		l.fail("GITHUB_APP_PRIVATE_KEY", "required: set GITHUB_APP_PRIVATE_KEY_FILE")
		return Secret{}
	}
	if blk, _ := pem.Decode([]byte(v)); blk == nil {
		l.fail("GITHUB_APP_PRIVATE_KEY", "is not PEM encoded")
		return Secret{}
	}
	return Secret{v: v}
}

func (l *loader) integer(name string, def, lo, hi int64) int64 {
	raw := strings.TrimSpace(l.e.Getenv(name))
	if raw == "" {
		return def
	}
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || n < lo || n > hi {
		l.fail(name, fmt.Sprintf("must be a whole number from %d to %d", lo, hi))
		return def
	}
	return n
}

func (l *loader) float(name string, def float64) float64 {
	raw := strings.TrimSpace(l.e.Getenv(name))
	if raw == "" {
		return def
	}
	f, err := strconv.ParseFloat(raw, 64)
	if err != nil || f <= 0 || f > 10000 {
		l.fail(name, "must be a number of gigabytes greater than 0")
		return def
	}
	return f
}

func (l *loader) duration(name string, def time.Duration) time.Duration {
	raw := strings.TrimSpace(l.e.Getenv(name))
	if raw == "" {
		return def
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d < time.Second || d > 6*time.Hour {
		l.fail(name, "must be a duration from 1s to 6h, such as 15m")
		return def
	}
	return d
}

func (l *loader) level(name string, def slog.Level) slog.Level {
	raw := strings.TrimSpace(l.e.Getenv(name))
	if raw == "" {
		return def
	}
	var lv slog.Level
	switch strings.ToLower(raw) {
	case "debug":
		lv = slog.LevelDebug
	case "info":
		lv = slog.LevelInfo
	case "warn", "warning":
		lv = slog.LevelWarn
	case "error":
		lv = slog.LevelError
	default:
		l.fail(name, "must be debug, info, warn or error")
		return def
	}
	return lv
}
