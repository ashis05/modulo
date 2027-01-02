package deploy

import (
	"fmt"
	"github.com/ashis05/modulo/agent/internal/runtimenames"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/ashis05/modulo/agent/internal/dockerx"
	"github.com/ashis05/modulo/contracts"
	"github.com/google/uuid"
)

// Limits and fixed values of an app container. The deploy code
// builds every container config here, so the hardening rules live in one place.
const (
	PidsLimit     = 256
	TmpSize       = "64m"
	LogMaxSize    = "10m"
	LogMaxFiles   = "3"
	FallbackUser  = "1000:1000"
	ProbeUser     = "65534:65534"
	ProbeMemory   = 16 << 20
	ProbePids     = 16
	ProbeNanoCPUs = 100_000_000 // 0.1 CPU
	restartPolicy = "unless-stopped"
	tmpfsOptions  = "size=" + TmpSize + ",noexec,nosuid,nodev,mode=1777"
)

// ProbeImage is the pinned busybox the health-check probe runs (pulled by
// digest from Docker Hub once and kept).
const ProbeImage = "busybox@sha256:a7dbc319b1438115a207e11930dc4bb3e643dcb3ec0bdd694bb36cd8fad289ec"

// ShortID is the last 8 hex digits of a UUID. A UUIDv7 starts with a
// timestamp, so its front would repeat between two deploys a minute apart.
func ShortID(id uuid.UUID) string {
	s := strings.ReplaceAll(id.String(), "-", "")
	return s[len(s)-8:]
}

// ContainerName is <prefix><app slug>-<deployment short id>; the prefix is
// APP_CONTAINER_PREFIX (default "modulo-").
func ContainerName(appSlug string, deploymentID uuid.UUID) string {
	return runtimenames.Get().AppPrefix + appSlug + "-" + ShortID(deploymentID)
}

// ProbeName is <prefix>probe-<deployment short id> (default modulo-probe-<id>).
func ProbeName(deploymentID uuid.UUID) string {
	return runtimenames.Get().AppPrefix + "probe-" + ShortID(deploymentID)
}

// ReleaseContainerName is <prefix>release-<app slug>-<deployment short id>
// (default modulo-release-<app>-<id>): the one-shot container of a release command.
func ReleaseContainerName(appSlug string, deploymentID uuid.UUID) string {
	return runtimenames.Get().AppPrefix + "release-" + appSlug + "-" + ShortID(deploymentID)
}

// AppUser keeps a user that is already a resolved number, and gives FallbackUser
// for anything that spells root (empty, "root", "0", "+0", "-0", "00:5", ...).
// It does not look up names: a name must go through ResolveAppUser first, and
// HardeningProblems refuses a spec whose user is not a plain numeric uid:gid.
func AppUser(user string) string {
	if dockerx.IsRootUser(user) {
		return FallbackUser
	}
	return user
}

// ResolveAppUser turns the image's USER into the numeric "uid:gid" the container
// runs as (the agent never sends a name, and never uid 0).
// passwd and group are the image's own /etc/passwd and /etc/group (nil when the
// image has none).
//
//   - Empty, "root" and any number Docker reads as 0 ("0", "+0", "-0", "00:5")
//     are the images that simply run as root: they get FallbackUser, as before.
//   - Any other user or group name is looked up in the image's files, the way the
//     daemon does at start. A name that maps to uid 0 (say "USER toor") is
//     refused, as is a name the image does not define.
//   - A numeric uid is kept ("1000:0" stays; gid 0 is allowed, see below).
//
// Group 0 is allowed on purpose. Without capabilities (cap-drop=ALL) gid 0 gives
// no privilege beyond files that happen to be group-0 owned, and many images
// built for OpenShift (random uid, gid 0) need it. Root is uid 0, not gid 0.
//
// The final string is resolved once more with the daemon's algorithm and must
// give the same numbers: a passwd line whose NAME is a number (e.g. "1000" with
// uid 0) would otherwise win over our numeric uid at start. That check also
// covers FallbackUser.
func ResolveAppUser(imageUser string, passwd, group []byte) (string, error) {
	user := FallbackUser
	if !dockerx.IsRootUser(imageUser) {
		uid, gid, err := dockerx.ExecUser(imageUser, passwd, group)
		if err != nil {
			return "", fmt.Errorf("the image's USER %q cannot be used: %w. Fix the Dockerfile: end it with a USER that exists in the image, preferably a number such as USER 1000:1000", imageUser, err)
		}
		if uid == 0 {
			return "", fmt.Errorf("the image's USER %q is uid 0 (root) in the image's /etc/passwd. Modulo runs apps as non-root only. Fix the Dockerfile: add a non-root user and end it with USER <name or number> (for example USER 1000:1000)", imageUser)
		}
		user = strconv.Itoa(uid) + ":" + strconv.Itoa(gid)
	}
	wantU, wantG, _ := dockerx.ExecUser(user, nil, nil)
	gotU, gotG, err := dockerx.ExecUser(user, passwd, group)
	if err != nil || gotU != wantU || gotG != wantG || gotU == 0 {
		return "", fmt.Errorf("the image's /etc/passwd or /etc/group has a user or group whose name is a number in %q, so the container would not run as %s. Fix the Dockerfile: remove that entry, or use another uid", user, user)
	}
	return user, nil
}

// reservedEnv are set by the platform and win over user values (the schema
// already refuses them as env var names).
var reservedEnv = map[string]bool{"PORT": true, "HOSTNAME": true}

// BuildSpec returns the hardened container spec for a deployment. It is pure.
// env is the app's decrypted variables; PORT and HOSTNAME are always ours.
func BuildSpec(d Deployment, env map[string]string, imageUser string) dockerx.ContainerSpec {
	name := ContainerName(d.AppSlug, d.DeploymentID)
	spec := dockerx.ContainerSpec{
		Name:            name,
		Image:           d.ImageRef,
		User:            AppUser(imageUser),
		CapDrop:         []string{"ALL"},
		NoNewPrivileges: true,
		ReadOnly:        d.ReadOnlyRootfs,
		PidsLimit:       PidsLimit,
		Memory:          int64(d.MemoryMb) << 20,
		NanoCPUs:        int64(d.CpuMillis) * 1_000_000,
		Network:         dockerx.NetworkName(d.ProjectID.String()),
		Aliases:         []string{name},
		Labels:          contracts.Labels(d.ProjectID.String(), d.AppSlug, d.DeploymentID.String()),
		Env:             envList(env, int(d.Port)),
		LogConfig:       LogConfig(),
		RestartPolicy:   restartPolicy,
	}
	if d.ReadOnlyRootfs {
		spec.Tmpfs = map[string]string{"/tmp": tmpfsOptions}
	}
	return spec
}

// BuildReleaseSpec returns the spec of the release-command container:
// the app's twin. It starts from BuildSpec, so the user, capabilities,
// no-new-privileges, read-only root, /tmp, limits, env and the project network
// are the app's, unchanged. Only these differ: the name, the entrypoint and
// command (/bin/sh -c <command>, replacing the image's entrypoint), no network
// alias (no DNS name), no restart policy, no Docker log (the output comes
// through the attach stream and is redacted before it is stored), and the
// modulo.release label. No ports, no mounts, no modulo_internal.
func BuildReleaseSpec(d Deployment, env map[string]string, imageUser, command string) dockerx.ContainerSpec {
	spec := BuildSpec(d, env, imageUser)
	spec.Name = ReleaseContainerName(d.AppSlug, d.DeploymentID)
	spec.Entrypoint = []string{"/bin/sh", "-c"}
	spec.Cmd = []string{command}
	spec.Aliases = nil
	spec.RestartPolicy = ""
	spec.LogConfig = dockerx.LogConfig{Type: "none"}
	labels := make(map[string]string, len(spec.Labels)+1)
	for k, v := range spec.Labels {
		labels[k] = v
	}
	labels[contracts.LabelRelease] = "1"
	spec.Labels = labels
	return spec
}

// LogConfig is the bounded json-file log setup every Modulo container uses.
func LogConfig() dockerx.LogConfig {
	return dockerx.LogConfig{Type: "json-file", Config: map[string]string{"max-size": LogMaxSize, "max-file": LogMaxFiles}}
}

// envList is KEY=value for the user's variables (sorted, so the spec is
// stable), then the two platform ones.
func envList(env map[string]string, port int) []string {
	keys := make([]string, 0, len(env))
	for k := range env {
		if !reservedEnv[k] {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	out := make([]string, 0, len(keys)+2)
	for _, k := range keys {
		out = append(out, k+"="+env[k])
	}
	return append(out, "PORT="+strconv.Itoa(port), "HOSTNAME=0.0.0.0")
}

// probeScript is the whole health check. It is a constant: the values it
// works on arrive as positional arguments ($1..$4), never spliced into the
// text. It makes a TCP connect (no path) or a raw HTTP/1.0 request (a path)
// once a second until the deadline, prints a line per attempt, and succeeds
// after two in a row. It does not follow redirects: 2xx and 3xx are healthy.
//
// The socket must stay open for writing until the status line has arrived.
// Piping the request into nc half-closes the connection at the end of input,
// and Node's HTTP server then drops it unless the reply is already written, so
// a health route that awaits anything would never pass. So nc -e hands the
// socket to a shell that sends the request and reads one line before it exits.
// That line leaves through fd 8 (busybox nc uses fd 3 for the socket itself).
// timeout bounds the attempt at 3 seconds, and head ends it as soon as the line
// is there (timeout's watcher holds the pipe for up to a second longer). exec
// 2>/dev/null hides nc's errors and the shell's "Terminated" notice.
const probeScript = `host=$1; port=$2; path=$3; timeout=$4
start=$(date +%s); streak=0; n=0
while [ $(( $(date +%s) - start )) -lt "$timeout" ]; do
  n=$((n+1))
  if [ -z "$path" ]; then
    if nc -z -w 2 "$host" "$port" 2>/dev/null; then ok=1; res="tcp connect ok"; else ok=0; res="tcp connect failed"; fi
  else
    line=$( exec 2>/dev/null; timeout 3 nc "$host" "$port" -e sh -c 'printf "GET %s HTTP/1.0\r\nHost: %s\r\nConnection: close\r\n\r\n" "$1" "$2"; read -r -n 512 line; printf "%s\n" "$line" >&8' sh "$path" "$host" 8>&1 >/dev/null | head -n 1 | tr -d '\r' )
    code=$(echo "$line" | cut -d' ' -f2)
    case "$code" in
      2??|3??) ok=1 ;;
      *) ok=0 ;;
    esac
    res="GET $path -> ${code:-no response}"
  fi
  if [ "$ok" = 1 ]; then streak=$((streak+1)); else streak=0; fi
  echo "attempt $n: $res ($streak of 2 in a row)"
  if [ "$streak" -ge 2 ]; then exit 0; fi
  sleep 1
done
echo "gave up after ${timeout}s"
exit 1`

var healthPathRe = regexp.MustCompile(`^/[A-Za-z0-9._~!$&'()*+,;=:@%/?-]{0,198}$`)

// ValidHealthPath reports whether a health path is safe to hand to the probe.
// The database already requires a leading "/" and under 200 characters.
func ValidHealthPath(p string) bool { return healthPathRe.MatchString(p) }

// ProbeSpec returns the hardened one-per-deploy probe container for the
// health check. target is the app container's name (its network alias).
func ProbeSpec(d Deployment, target string) (dockerx.ContainerSpec, error) {
	path := ""
	if d.HealthPath.Valid && d.HealthPath.String != "" {
		path = d.HealthPath.String
		if !ValidHealthPath(path) {
			return dockerx.ContainerSpec{}, fmt.Errorf("health check path %q has characters that are not allowed", path)
		}
	}
	timeout := int(d.HealthTimeoutSeconds)
	if timeout < 10 || timeout > 300 {
		return dockerx.ContainerSpec{}, fmt.Errorf("health check timeout %d is outside 10 to 300 seconds", timeout)
	}
	return dockerx.ContainerSpec{
		Name:            ProbeName(d.DeploymentID),
		Image:           ProbeImage,
		Cmd:             []string{"sh", "-c", probeScript, "probe", target, strconv.Itoa(int(d.Port)), path, strconv.Itoa(timeout)},
		User:            ProbeUser,
		CapDrop:         []string{"ALL"},
		NoNewPrivileges: true,
		ReadOnly:        true,
		PidsLimit:       ProbePids,
		Memory:          ProbeMemory,
		NanoCPUs:        ProbeNanoCPUs,
		Network:         dockerx.NetworkName(d.ProjectID.String()),
		// No app label: probes are not app containers (reconcile and the log
		// filters key on that label).
		Labels: map[string]string{
			contracts.LabelProject:    d.ProjectID.String(),
			contracts.LabelDeployment: d.DeploymentID.String(),
			contracts.LabelProbe:      "1",
		},
		LogConfig:  dockerx.LogConfig{Type: "json-file", Config: map[string]string{"max-size": "1m", "max-file": "1"}},
		AutoRemove: true,
	}, nil
}
