package dockerx

import (
	"fmt"
	"strings"

	"github.com/ashis05/modulo/contracts"
)

// Fixed sizes of the browser helper and the desktop gateway. The checks below
// assert them so a spec cannot quietly grow.
const (
	HelperPids      = 64
	HelperMemory    = 96 << 20
	HelperNanoCPUs  = 500_000_000 // 0.5 CPU
	GatewayPids     = 64
	GatewayMemory   = 32 << 20
	GatewayNanoCPUs = 100_000_000 // 0.1 CPU
	// The dump and restore helper: a container from the database's own
	// image running pg_dump, psql or redis-cli. pg_dump plus gzip needs more than
	// the Go browser helper's 96 MiB, so it gets 128 MiB.
	DumpPids     = 64
	DumpMemory   = 128 << 20
	DumpNanoCPUs = 500_000_000 // 0.5 CPU
	DumpTmpSize  = "16m"
)

// DatabaseHardeningProblems lists what is wrong with a database container spec;
// empty means it is hardened. tableMount is the data path from the
// static per-version table in dbmgr/images.go (redis:8 declares no VOLUME, so it
// is never read from the image). A wrong target makes Docker create an
// anonymous volume that silently holds the data.
func DatabaseHardeningProblems(s ContainerSpec, tableMount string) []string {
	var p []string
	add := func(format string, a ...any) { p = append(p, fmt.Sprintf(format, a...)) }
	if !strings.Contains(s.User, ":") || IsRootUser(s.User) {
		add("user %q is not an explicit non-root uid:gid", s.User)
	}
	if len(s.CapDrop) != 1 || s.CapDrop[0] != "ALL" {
		add("cap drop is %v, want [ALL]", s.CapDrop)
	}
	if !s.NoNewPrivileges {
		add("no-new-privileges is off")
	}
	if !s.ReadOnly {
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
	projectNetworkOnly(s, add)
	// There is no port field on ContainerSpec, so nothing can be published.
	for _, l := range []string{contracts.LabelApp, contracts.LabelDeployment} {
		if contracts.HasLabel(s.Labels, l) {
			add("label %s must not be set (it would make reconcile and app delete treat this as an app)", l)
		}
	}
	for _, l := range []string{contracts.LabelProject, contracts.LabelDatabase} {
		if s.Labels[l] == "" {
			add("label %s is missing", l)
		}
	}
	if contracts.LabelValueOf(s.Labels, contracts.LabelKind) != contracts.KindDatabase {
		add("label %s is %q, want %q", contracts.LabelKind, contracts.LabelValueOf(s.Labels, contracts.LabelKind), contracts.KindDatabase)
	}
	if s.RestartPolicy != "unless-stopped" {
		add("restart policy is %q, want unless-stopped", s.RestartPolicy)
	}
	if s.LogConfig.Type == "" {
		add("no log config")
	}
	if len(s.Mounts) != 1 {
		add("has %d mounts, want exactly one named volume", len(s.Mounts))
	} else {
		m := s.Mounts[0]
		switch {
		case m.Source == "" || strings.HasPrefix(m.Source, "/"):
			add("mount source %q is not a named volume", m.Source)
		case m.ReadOnly:
			add("the data mount is read-only")
		case m.Subpath != "":
			add("the data mount has a subpath")
		}
		if tableMount == "" || m.Target != tableMount {
			add("mount target %q is not the table path %q", m.Target, tableMount)
		}
	}
	return p
}

// HelperHardeningProblems is the check for modulo-dbq, the browser's one-shot
// helper. It holds a credential for under a second, read from stdin.
func HelperHardeningProblems(s ContainerSpec) []string {
	var p []string
	add := func(format string, a ...any) { p = append(p, fmt.Sprintf(format, a...)) }
	commonNonRoot(s, add)
	projectNetworkOnly(s, add)
	if !s.ReadOnly {
		add("root filesystem is writable")
	}
	if len(s.Mounts) > 0 {
		add("has %d mounts", len(s.Mounts))
	}
	if len(s.Env) > 0 {
		add("has env (the credential arrives on stdin)")
	}
	if s.PidsLimit != HelperPids {
		add("pids limit is %d, want %d", s.PidsLimit, HelperPids)
	}
	if s.Memory != HelperMemory {
		add("memory is %d, want %d", s.Memory, HelperMemory)
	}
	if s.NanoCPUs != HelperNanoCPUs {
		add("cpu is %d, want %d", s.NanoCPUs, HelperNanoCPUs)
	}
	if contracts.LabelValueOf(s.Labels, contracts.LabelDbq) != "1" {
		add("label %s is not 1", contracts.LabelDbq)
	}
	if !s.AutoRemove {
		add("auto-remove is off")
	}
	if s.RestartPolicy != "" {
		add("restart policy %q on a one-shot", s.RestartPolicy)
	}
	return p
}

// DumpHelperSpec is the one-shot helper that dumps or restores a database
// It runs from the database's OWN image, so the client tools match
// the server's version, as the image's own user (user is "70:70" for Postgres,
// "999:1000" for Redis), with every capability dropped, a read-only root, a
// small noexec tmpfs, and only the project's network. The credential arrives on
// stdin (never env or argv) and no log is kept: a dump's stderr can name tables.
// cmd is the command to run (sh -c '...'); the caller builds it from fixed text.
func DumpHelperSpec(name, image, user, network string, cmd []string) ContainerSpec {
	return ContainerSpec{
		Name:            name,
		Image:           image,
		Cmd:             cmd,
		User:            user,
		CapDrop:         []string{"ALL"},
		NoNewPrivileges: true,
		ReadOnly:        true,
		Tmpfs:           map[string]string{"/tmp": "size=" + DumpTmpSize + ",noexec,nosuid,nodev,mode=1777"},
		PidsLimit:       DumpPids,
		Memory:          DumpMemory,
		NanoCPUs:        DumpNanoCPUs,
		Network:         network,
		Labels:          map[string]string{contracts.LabelDump: "1"},
		LogConfig:       LogConfig{Type: "none"},
		AutoRemove:      true,
	}
}

// DumpHelperHardeningProblems is the check for DumpHelperSpec: empty means it
// is hardened. The user must be the image's own explicit non-root
// uid:gid (a root-started image would make pg_dump refuse or run as root).
func DumpHelperHardeningProblems(s ContainerSpec) []string {
	var p []string
	add := func(format string, a ...any) { p = append(p, fmt.Sprintf(format, a...)) }
	commonNonRoot(s, add)
	projectNetworkOnly(s, add)
	if !strings.Contains(s.User, ":") {
		add("user %q is not an explicit uid:gid", s.User)
	}
	if !s.ReadOnly {
		add("root filesystem is writable")
	}
	if len(s.Mounts) > 0 {
		add("has %d mounts", len(s.Mounts))
	}
	if len(s.Env) > 0 {
		add("has env (the credential arrives on stdin)")
	}
	if len(s.Tmpfs) != 1 {
		add("has %d tmpfs mounts, want exactly /tmp", len(s.Tmpfs))
	} else if o, ok := s.Tmpfs["/tmp"]; !ok || !strings.Contains(o, "noexec") || !strings.Contains(o, "size="+DumpTmpSize) {
		add("tmpfs /tmp is %q, want size=%s with noexec", o, DumpTmpSize)
	}
	if s.PidsLimit != DumpPids {
		add("pids limit is %d, want %d", s.PidsLimit, DumpPids)
	}
	if s.Memory != DumpMemory {
		add("memory is %d, want %d", s.Memory, DumpMemory)
	}
	if s.NanoCPUs != DumpNanoCPUs {
		add("cpu is %d, want %d", s.NanoCPUs, DumpNanoCPUs)
	}
	if s.LogConfig.Type != "none" {
		add("log driver is %q, want none (a dump's diagnostics can name tables)", s.LogConfig.Type)
	}
	if contracts.LabelValueOf(s.Labels, contracts.LabelDump) != "1" {
		add("label %s is not 1", contracts.LabelDump)
	}
	for _, l := range []string{contracts.LabelApp, contracts.LabelDeployment, contracts.LabelDatabase, contracts.LabelDbq} {
		if contracts.HasLabel(s.Labels, l) {
			add("label %s must not be set", l)
		}
	}
	if !s.AutoRemove {
		add("auto-remove is off")
	}
	if s.RestartPolicy != "" {
		add("restart policy %q on a one-shot", s.RestartPolicy)
	}
	return p
}

// GatewayHardeningProblems is the check for modulo-dbgate.
func GatewayHardeningProblems(s ContainerSpec) []string {
	var p []string
	add := func(format string, a ...any) { p = append(p, fmt.Sprintf(format, a...)) }
	commonNonRoot(s, add)
	projectNetworkOnly(s, add)
	if !s.ReadOnly {
		add("root filesystem is writable")
	}
	if s.PidsLimit != GatewayPids {
		add("pids limit is %d, want %d", s.PidsLimit, GatewayPids)
	}
	if s.Memory != GatewayMemory {
		add("memory is %d, want %d", s.Memory, GatewayMemory)
	}
	if s.NanoCPUs != GatewayNanoCPUs {
		add("cpu is %d, want %d", s.NanoCPUs, GatewayNanoCPUs)
	}
	if len(s.Mounts) != 1 {
		add("has %d mounts, want exactly one read-only named-volume subpath", len(s.Mounts))
	} else {
		m := s.Mounts[0]
		if m.Source == "" || strings.HasPrefix(m.Source, "/") || strings.Contains(m.Source, "docker.sock") {
			add("mount source %q is not a named volume", m.Source)
		}
		if !m.ReadOnly {
			add("the mount is writable")
		}
		if m.Subpath == "" {
			add("the mount has no subpath")
		}
	}
	for _, e := range s.Env {
		k, _, _ := strings.Cut(e, "=")
		u := strings.ToUpper(k)
		for _, bad := range []string{"PASSWORD", "SECRET", "TOKEN", "KEY", "VERIFIER"} {
			if strings.Contains(u, bad) {
				add("env %s looks like a secret", k)
			}
		}
	}
	if s.RestartPolicy != "unless-stopped" && s.RestartPolicy != "" {
		add("restart policy %q", s.RestartPolicy)
	}
	return p
}

func commonNonRoot(s ContainerSpec, add func(string, ...any)) {
	if IsRootUser(s.User) {
		add("user %q is root or empty", s.User)
	}
	if len(s.CapDrop) != 1 || s.CapDrop[0] != "ALL" {
		add("cap drop is %v, want [ALL]", s.CapDrop)
	}
	if !s.NoNewPrivileges {
		add("no-new-privileges is off")
	}
	if s.LogConfig.Type == "" {
		add("no log config")
	}
}

// projectNetworkOnly: exactly one network, a project network. Never
// modulo_internal, the monitoring network or "none".
func projectNetworkOnly(s ContainerSpec, add func(string, ...any)) {
	if s.Network == "" {
		add("no network")
	} else if !strings.HasPrefix(s.Network, NetworkPrefix) {
		add("network %q is not a project network (proj_<id>)", s.Network)
	}
}
