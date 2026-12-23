// Package dockerx is the agent's only view of Docker (only
// the agent process has docker.sock). Everything the deploy code
// needs is on the Docker interface, so it can be tested with Fake and the real
// client (docker.go) is the only file that imports the SDK.
//
// A ContainerSpec spells out every hardening field. The real implementation
// maps each one to the Docker API and must not add defaults of its own, and a
// test can assert the fields with HardeningProblems.
package dockerx

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/ashis05/modulo/agent/internal/config"
)

// The two fixed address ranges. They are mirrored in deploy/compose.yml
// (modulo_build) and deploy/firewall/; change all three together.
const (
	// BuildSubnet is the modulo_build network (buildkitd and the agent).
	BuildSubnet = "10.199.0.0/24"
	// ProjectPool is the pool the per-project networks come from, one /24 each.
	// projects.subnet_index N maps to 10.200.N.0/24 (see ProjectSubnet).
	ProjectPool = "10.200.0.0/16"
)

// NetworkPrefix is the name prefix of every project network.
const NetworkPrefix = "proj_"

// NetworkName is the Docker network for a project.
func NetworkName(projectID string) string { return NetworkPrefix + projectID }

// ProjectSubnet is the /24 for projects.subnet_index (1 to 254).
func ProjectSubnet(index int) (string, error) {
	if index < 1 || index > 254 {
		return "", fmt.Errorf("subnet index %d out of range 1..254", index)
	}
	return fmt.Sprintf("10.200.%d.0/24", index), nil
}

// NetworkSpec describes a project network. Not internal (apps need outbound
// internet) and inter-container traffic inside it is allowed.
type NetworkSpec struct {
	ProjectID   string
	SubnetIndex int
	Labels      map[string]string
}

// PullAuth is the registry login for PullImage. The password is a
// config.Secret so it prints as [redacted].
type PullAuth struct {
	User     string
	Password config.Secret
}

// LogConfig is the container's log driver setup (bounded, so logs can't fill the disk).
type LogConfig struct {
	Type   string
	Config map[string]string
}

// Mount is a bind or named-volume mount. App containers and probes have none;
// it exists for RunOneOff (registry garbage collection).
type Mount struct {
	Source   string
	Target   string
	ReadOnly bool
	// Subpath mounts only this path inside a named volume (the
	// gateway's grants file). Empty mounts the whole source.
	Subpath string
}

// Healthcheck is a Docker health check (database containers).
type Healthcheck struct {
	// Test is the Docker form, e.g. ["CMD-SHELL", "pg_isready ..."] or ["CMD", ...].
	Test        []string
	Interval    time.Duration
	Timeout     time.Duration
	Retries     int
	StartPeriod time.Duration
}

// ContainerSpec is everything needed to create a container. Every hardening
// setting is its own field on purpose.
type ContainerSpec struct {
	Name  string
	Image string
	// Cmd overrides the image command (probes, one-off jobs). Empty uses the image's.
	Cmd []string
	// Entrypoint, when set, replaces the image's ENTRYPOINT (the release
	// command runs as /bin/sh -c <command>; without this the command would be
	// appended to the image's entrypoint). Empty keeps the image's.
	Entrypoint []string
	// User is "uid:gid". Never root for apps and probes.
	User string
	// CapDrop must be ["ALL"] for apps and probes.
	CapDrop []string
	// CapAdd is empty for every app, probe and database. Only the one-off volume
	// copy of database_rename adds capabilities, because it runs as root to
	// keep owners and modes.
	CapAdd []string
	// NoNewPrivileges sets the no-new-privileges security option.
	NoNewPrivileges bool
	// ReadOnly makes the root filesystem read-only.
	ReadOnly bool
	// Tmpfs maps a path to its mount options, e.g. "/tmp": "size=64m,noexec,nosuid,nodev,mode=1777".
	Tmpfs map[string]string
	// PidsLimit, Memory (bytes) and NanoCPUs must all be set.
	PidsLimit int64
	Memory    int64
	NanoCPUs  int64
	// Network is the single network the container joins. "none" is allowed for one-off jobs.
	Network string
	// Aliases are extra DNS names on Network.
	Aliases []string
	Labels  map[string]string
	// Env is KEY=value, plaintext, built in memory only.
	Env       []string
	LogConfig LogConfig
	Mounts    []Mount
	// AutoRemove removes the container when it exits (probes and one-off jobs).
	AutoRemove bool
	// RestartPolicy is "unless-stopped" for apps, "" (no) for probes.
	RestartPolicy string
	// Healthcheck is set for database containers. Nil keeps the image's.
	Healthcheck *Healthcheck
	// ShmSize is /dev/shm in bytes (Postgres). Zero keeps Docker's default.
	ShmSize int64
	// StopTimeout is the grace period before SIGKILL on stop. Nil keeps Docker's default.
	StopTimeout *time.Duration
}

// ContainerState is what InspectState reports.
type ContainerState struct {
	Exists     bool
	Running    bool
	Restarting bool
	OOMKilled  bool
	ExitCode   int
	Status     string // Docker's own word: running, exited, ...
	ID         string
	StartedAt  time.Time
	// Health is the Docker health status: "healthy", "unhealthy", "starting", or ""
	// when the container has no health check.
	Health string
}

// LogLine is one line of a container's output. Text has no trailing
// newline. Docker's own 16 KB parts of one long line are already joined (see
// FollowLogs). It is cut at LogLineRawMax only, NOT at 4 KB: the caller must
// redact the whole line first and cut afterwards, or half a secret could be
// left visible. Never log Text.
type LogLine struct {
	TS     time.Time
	Stream string // "stdout" | "stderr"
	Text   string
	// Truncated: the line was longer than LogLineRawMax and Text is only its
	// start. A secret could sit across the cut, so a caller that shows such a
	// line must make sure the cut itself is never visible (see obs/rawredact).
	Truncated bool
}

// LogLineRawMax is the longest raw line FollowLogs returns (before redaction).
// It bounds memory: a tail holds at most a few lines of this size.
const LogLineRawMax = 256 << 10

// LogLineMax is the length a line is cut to AFTER redaction (the same as
// contracts.ObsLineMaxBytes).
const LogLineMax = 4096

// ContainerEvent is one Docker container event.
type ContainerEvent struct {
	Action   string // "die", "oom", "kill", "stop", "start", ...
	ID       string
	Name     string
	Labels   map[string]string
	ExitCode *int   // set on "die"
	Signal   string // set on "kill": the signal number as text
	Time     time.Time
}

// RestartInfo is what a crash record needs from a container, read at once after
// a die event (before the restart policy's next run overwrites it).
type RestartInfo struct {
	Exists       bool
	Running      bool
	RestartCount int
	// Restarting: the daemon is waiting to restart the container (the restart
	// policy's back-off); RestartCount does not include that coming restart yet.
	Restarting bool
	ExitCode   int
	OOMKilled  bool
	StartedAt  time.Time
	FinishedAt time.Time
}

// EnvVar is one KEY=value of a container's environment.
type EnvVar struct{ Key, Value string }

// ContainerEnv is what the redactor needs from a running container: the
// variables it was started with that its image does not set itself (the values
// an env edit may since have changed). Memory only: the values are secrets.
type ContainerEnv struct {
	Exists bool
	Env    []EnvVar
}

// DiskUsage is Docker's own disk numbers (the platform view). VolumeBytes
// is per volume name so the caller can tell the BuildKit volume (Modulo's real
// build cache, inside VolumesBytes) from database volumes.
type DiskUsage struct {
	ImagesBytes     int64
	BuildCacheBytes int64
	ContainersBytes int64
	VolumesBytes    int64
	VolumeBytes     map[string]int64
}

// ErrNotImplemented is returned by the real client for a method that is
// not built. Callers treat it like any other Docker failure.
var ErrNotImplemented = errors.New("dockerx: not implemented yet")

// ContainerInfo is one row from ListByLabel.
type ContainerInfo struct {
	ID      string
	Name    string
	Image   string
	Labels  map[string]string
	Running bool
	// Networks are the names of the networks the container is on.
	Networks []string
}

// Docker is every Docker call the deploy phase makes.
type Docker interface {
	// EnsureNetwork creates proj_<id> with its fixed /24 if it is missing, and
	// reports whether it did. Idempotent, and tolerant of a creation race.
	EnsureNetwork(ctx context.Context, n NetworkSpec) (created bool, err error)
	// RemoveNetwork removes a project network (a no-op if it is gone).
	RemoveNetwork(ctx context.Context, name string) error
	// ConnectNetwork joins a container to a network. "Already connected" is success.
	ConnectNetwork(ctx context.Context, container, network string) error
	// DisconnectNetwork removes a container from a network (the agent does this
	// to Traefik before removing a project network). Not connected, a missing
	// network or a missing container are all success.
	DisconnectNetwork(ctx context.Context, container, network string) error
	// PullImage pulls ref with the registry login.
	PullImage(ctx context.Context, ref string, auth PullAuth) error
	// ImageExists reports whether ref is in the local image store. It never
	// contacts a registry. Only "not found" is (false, nil); other errors are errors.
	ImageExists(ctx context.Context, ref string) (bool, error)
	// InspectImageUser returns the image's Config.User ("" means root).
	InspectImageUser(ctx context.Context, ref string) (string, error)
	// ImageAccounts returns the contents of the image's /etc/passwd and
	// /etc/group (nil for a file the image does not have). It creates a
	// container that is never started, copies the two files out and removes it.
	ImageAccounts(ctx context.Context, ref string) (passwd, group []byte, err error)
	// CreateAndStart creates and starts a container from the spec and returns its ID.
	CreateAndStart(ctx context.Context, spec ContainerSpec) (id string, err error)
	// Stop stops a container, waiting up to timeout before SIGKILL. Missing is success.
	Stop(ctx context.Context, name string, timeout time.Duration) error
	// Remove force-removes a container and its anonymous volumes. Missing is
	// success. Database code must use RemoveKeepVolumes, never this.
	Remove(ctx context.Context, name string) error
	// InspectState reports a container's state; Exists is false if it is missing.
	InspectState(ctx context.Context, name string) (ContainerState, error)
	// RunProbe runs a short-lived hardened probe container to completion and
	// returns its exit code and combined output (the health check).
	RunProbe(ctx context.Context, spec ContainerSpec) (exitCode int, logs string, err error)
	// ListByLabel lists containers (running or not) that have all the labels.
	ListByLabel(ctx context.Context, labels map[string]string) ([]ContainerInfo, error)
	// RemoveImage removes an image from the local daemon. Missing is success.
	RemoveImage(ctx context.Context, ref string) error
	// RunOneOff runs a container to completion (registry garbage collection).
	RunOneOff(ctx context.Context, spec ContainerSpec) (exitCode int, logs string, err error)
	// StartContainer and StopContainer start and stop an existing platform
	// container by name (the registry during GC).
	StartContainer(ctx context.Context, name string) error
	StopContainer(ctx context.Context, name string) error
	// WatchStarts subscribes to Docker "start" events for the container with
	// this name. Each start sends one value on the first channel. If the stream
	// fails or closes, the error is sent on the second channel and the
	// subscription is over; the caller subscribes again. Both stop when ctx ends.
	WatchStarts(ctx context.Context, name string) (<-chan struct{}, <-chan error)

	// RunConnector starts the Mode 2 cloudflared connector from spec.Hardened(),
	// replacing a container of the same name. The implementation must
	// use Hardened() unchanged.
	RunConnector(ctx context.Context, spec ConnectorSpec) error
	// RemoveConnector force-removes the connector by name. Missing is success.
	RemoveConnector(ctx context.Context, name string) error
	// ConnectorRunning reports whether the named connector container is running.
	ConnectorRunning(ctx context.Context, name string) (bool, error)

	// Managed databases. Implemented in volumes.go, exec.go and oneshot.go; a Fake
	// implements them for tests.

	// EnsureVolume creates a named volume with the labels if it is missing. Idempotent.
	EnsureVolume(ctx context.Context, name string, labels map[string]string) error
	// VolumeExists reports whether a named volume exists.
	VolumeExists(ctx context.Context, name string) (bool, error)
	// RemoveVolume removes a named volume. It refuses (an error) unless the volume
	// carries every label in requireLabel, so only database volumes can go. A
	// missing volume is success.
	RemoveVolume(ctx context.Context, name string, requireLabel map[string]string) error
	// VolumeSizes returns bytes used per volume name, for volumes that have the
	// label key. It uses the disk-usage call restricted to volumes (cheap).
	VolumeSizes(ctx context.Context, labelKey string) (map[string]int64, error)
	// RemoveKeepVolumes force-removes a container WITHOUT removing its volumes.
	// Missing is success. Database code uses this instead of Remove.
	RemoveKeepVolumes(ctx context.Context, name string) error
	// Exec runs cmd inside a running container. stdin carries SQL or commands
	// (never argv, never env). env is KEY=value for the exec only (for example
	// REDISCLI_AUTH). out is stdout and stderr, capped at maxOut bytes.
	Exec(ctx context.Context, name string, cmd []string, stdin io.Reader, env []string, maxOut int64) (exitCode int, out string, err error)
	// RunOneShot creates a hardened container from spec, attaches stdin, starts
	// it, reads stdout (capped at maxOut), kills it at the deadline or when ctx
	// ends, and removes it (the browser helper, modulo-dbq).
	RunOneShot(ctx context.Context, spec ContainerSpec, stdin []byte, maxOut int64, deadline time.Duration) (stdout []byte, exitCode int, err error)
	// RunOneShotStream is RunOneShot for streams (for dumps and restores):
	// stdout is copied to the writer as it arrives, stdin is read from a reader,
	// and the container is killed and removed at the deadline, when ctx ends or
	// when the writer fails (ErrOneShotWrite). stderr is dropped.
	RunOneShotStream(ctx context.Context, spec ContainerSpec, stdin io.Reader, stdout io.Writer, deadline time.Duration) (exitCode int, err error)
	// RunOneShotStreamBoth is RunOneShotStream with stderr kept: both streams go to
	// their writers (the release command: a migration tool writes errors to stderr).
	// Same kill-and-remove rules and errors. Do not use it where stderr can name data.
	RunOneShotStreamBoth(ctx context.Context, spec ContainerSpec, stdin io.Reader, stdout, stderr io.Writer, deadline time.Duration) (exitCode int, err error)

	// Observability. Implemented in logs.go, events.go and usage.go; a client that
	// does not implement one returns ErrNotImplemented.

	// FollowLogs streams a container's output: the last tail lines (0 = none,
	// negative = all), then new lines, only those after since when it is not
	// zero. Lines are demultiplexed by stream and sent in order. Docker splits a
	// line over 16 KB into parts (and puts a timestamp before each); FollowLogs
	// joins the parts back into one line, so redaction sees the whole line. A
	// line is cut at LogLineRawMax (LogLine.Truncated), never at 4 KB. A
	// container that is removed or stops ends the stream: the first channel is
	// closed. A failure is sent on the second channel and the stream ends. Both
	// end when ctx ends. At most a handful of lines are buffered.
	FollowLogs(ctx context.Context, name string, since time.Time, tail int) (<-chan LogLine, <-chan error)
	// WatchContainerEvents streams container events for containers that have
	// every given label key (value "" = any). A failed or closed stream sends one
	// error and ends; the caller subscribes again with a back-off.
	WatchContainerEvents(ctx context.Context, labels map[string]string) (<-chan ContainerEvent, <-chan error)
	// InspectRestart reads exit code, OOM flag, restart count and times.
	InspectRestart(ctx context.Context, name string) (RestartInfo, error)
	// DiskUsage asks the daemon for images, build cache, containers and volumes.
	DiskUsage(ctx context.Context) (DiskUsage, error)
	// InspectEnv reads a container's Config.Env minus the entries its image sets
	// itself (same key and value). A missing container is not an error: Exists
	// is false. The values are secrets: never log them or put them in an error.
	InspectEnv(ctx context.Context, name string) (ContainerEnv, error)
}

// IsRootUser reports whether a Docker "user[:group]" string means root by its
// spelling: empty (the image's own user, which we treat as root), "root", or a
// number that Docker reads as 0 ("0", "00", "+0", "-0"). It cannot see a user
// name that the image's /etc/passwd maps to 0; ExecUser does that.
func IsRootUser(user string) bool {
	uid, _, _ := strings.Cut(user, ":")
	if uid == "" || uid == "root" {
		return true
	}
	n, ok := ParseID(uid)
	return ok && n == 0
}

// IsNumericUser reports whether user is exactly "uid:gid" in plain decimal (no
// sign, no leading zeros) with a uid other than 0. This is the only shape the
// agent gives Docker for an app.
func IsNumericUser(user string) bool {
	u, g, ok := strings.Cut(user, ":")
	plain := func(s string) (int, bool) {
		n, ok := ParseID(s)
		return n, ok && n >= 0 && strconv.Itoa(n) == s
	}
	uid, ok1 := plain(u)
	_, ok2 := plain(g)
	return ok && ok1 && ok2 && uid != 0
}

// HardeningProblems lists what is wrong with an app or probe spec; empty means
// it is hardened. Tests assert this on every spec the
// deploy code builds. allowWritableRoot is for the per-app "writable
// filesystem" toggle: everything else still applies.
func HardeningProblems(s ContainerSpec, allowWritableRoot bool) []string {
	var p []string
	add := func(format string, a ...any) { p = append(p, fmt.Sprintf(format, a...)) }
	if IsRootUser(s.User) {
		add("user %q is root or empty", s.User)
	} else if !IsNumericUser(s.User) {
		add("user %q is not a numeric uid:gid", s.User)
	}
	if len(s.CapDrop) != 1 || s.CapDrop[0] != "ALL" {
		add("cap drop is %v, want [ALL]", s.CapDrop)
	}
	if !s.NoNewPrivileges {
		add("no-new-privileges is off")
	}
	if !s.ReadOnly && !allowWritableRoot {
		add("root filesystem is writable")
	}
	if s.PidsLimit <= 0 {
		add("no pids limit")
	}
	if s.Memory <= 0 {
		add("no memory limit")
	}
	if s.NanoCPUs <= 0 {
		add("no cpu limit")
	}
	if s.Network == "" {
		add("no network")
	} else if !strings.HasPrefix(s.Network, NetworkPrefix) {
		add("network %q is not a project network (proj_<id>)", s.Network)
	}
	if len(s.Mounts) > 0 {
		add("has %d mounts", len(s.Mounts))
	}
	if s.LogConfig.Type == "" {
		add("no log config")
	}
	return p
}
