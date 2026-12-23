//go:build integration

package build

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ashis05/modulo/contracts"
	bkclient "github.com/moby/buildkit/client"
)

// Dockerfile and build tricks fail.
//
// The test starts a throwaway rootless buildkitd configured like deploy/compose.yml's
// (same image, same buildkitd.toml, seccomp and apparmor unconfined as rootless needs,
// no --allow-insecure-entitlement, memory and pids limits), on its own Docker network.
// The only differences are on the access side: it listens on TCP, published on
// 127.0.0.1 with a random port, so the test can reach it without a shared socket volume.
// Every build uses the agent's real SolveOpt; the only change is that the image
// export is dropped, because there is no registry here and the tests read the build
// log instead.
//
// MODULO_ESCAPE_BUILDKIT_IMAGE overrides the buildkitd image.

const defaultBuildkitImage = "moby/buildkit:v0.35.1-rootless"

type escBuildkit struct {
	addr string
}

var (
	escOnce sync.Once
	escBK   *escBuildkit
	escSkip string
	escName string
	escNet  string
)

// startEscapeBuildkit starts buildkitd once for the package's escape tests.
func startEscapeBuildkit(t *testing.T) *escBuildkit {
	t.Helper()
	escOnce.Do(func() {
		if _, err := exec.LookPath("docker"); err != nil {
			escSkip = "docker CLI not installed"
			return
		}
		if out, err := exec.Command("docker", "info", "--format", "{{.ServerVersion}}").CombinedOutput(); err != nil {
			escSkip = "no docker daemon: " + strings.TrimSpace(string(out))
			return
		}
		img := os.Getenv("MODULO_ESCAPE_BUILDKIT_IMAGE")
		if img == "" {
			img = defaultBuildkitImage
		}
		if out, err := exec.Command("docker", "image", "inspect", img).CombinedOutput(); err != nil {
			if out, err := exec.Command("docker", "pull", "-q", img).CombinedOutput(); err != nil {
				escSkip = "cannot pull " + img + ": " + strings.TrimSpace(string(out))
				return
			}
			_ = out
		}
		toml, err := filepath.Abs(filepath.Join("..", "..", "..", "deploy", "buildkitd.toml"))
		if err != nil || fileMissing(toml) {
			escSkip = "deploy/buildkitd.toml not found"
			return
		}
		suffix := fmt.Sprintf("%d", time.Now().UnixNano()%1_000_000_000)
		escNet, escName = "modulo-esc-net-"+suffix, "modulo-esc-bk-"+suffix
		if out, err := exec.Command("docker", "network", "create", escNet).CombinedOutput(); err != nil {
			escSkip = "cannot create a network: " + strings.TrimSpace(string(out))
			return
		}
		args := []string{"run", "-d", "--name", escName, "--network", escNet,
			"--security-opt", "seccomp=unconfined", "--security-opt", "apparmor=unconfined",
			"--memory", "2g", "--memory-swap", "2g", "--pids-limit", "1024",
			"-p", "127.0.0.1::1234",
			"-v", toml + ":/etc/buildkit/buildkitd.toml:ro",
			img, "--addr", "tcp://0.0.0.0:1234", "--config=/etc/buildkit/buildkitd.toml", "--oci-worker-no-process-sandbox"}
		if out, err := exec.Command("docker", args...).CombinedOutput(); err != nil {
			escSkip = "cannot start buildkitd: " + strings.TrimSpace(string(out))
			return
		}
		out, err := exec.Command("docker", "port", escName, "1234/tcp").CombinedOutput()
		if err != nil {
			escSkip = "no buildkitd port: " + strings.TrimSpace(string(out))
			return
		}
		hostport := strings.TrimSpace(strings.Split(string(out), "\n")[0])
		addr := "tcp://" + hostport
		for i := 0; i < 60; i++ {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			c, err := bkclient.New(ctx, addr)
			if err == nil {
				_, err = c.ListWorkers(ctx)
				_ = c.Close()
			}
			cancel()
			if err == nil {
				escBK = &escBuildkit{addr: addr}
				return
			}
			time.Sleep(time.Second)
		}
		logs, _ := exec.Command("docker", "logs", "--tail", "20", escName).CombinedOutput()
		escSkip = "buildkitd did not become ready: " + strings.TrimSpace(string(logs))
	})
	if escBK == nil {
		t.Skip("throwaway BuildKit not available: " + escSkip)
	}
	return escBK
}

func fileMissing(p string) bool { _, err := os.Stat(p); return err != nil }

// TestMain-less cleanup: the last escape test removes the container and network.
func stopEscapeBuildkit() {
	if escName != "" {
		_ = exec.Command("docker", "rm", "-f", "-v", escName).Run()
	}
	if escNet != "" {
		_ = exec.Command("docker", "network", "rm", escNet).Run()
	}
}

// escBuild runs one build with the agent's SolveOpt and returns the build log and error.
// files are written into the context directory; the context's parent holds a canary
// file the build must never see.
func escBuild(t *testing.T, bk *escBuildkit, files map[string]string, links map[string]string, timeout time.Duration) (string, error) {
	t.Helper()
	parent := t.TempDir()
	dir := filepath.Join(parent, "ctx")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(parent, "secret"), []byte(hostCanary), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, body := range files {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for name, target := range links {
		if err := os.Symlink(target, filepath.Join(dir, name)); err != nil {
			t.Fatal(err)
		}
	}
	opt, err := SolveOpt(SolveParams{
		Addr: bk.addr, Mode: contracts.BuildModeDockerfile, ContextDir: dir,
		PushRef: "registry:5000/esc/app:" + strings.Repeat("a", 40), RegistryHost: "registry:5000",
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(opt.AllowedEntitlements) != 0 {
		t.Fatalf("SolveOpt grants entitlements %v", opt.AllowedEntitlements)
	}
	opt.Exports = nil // no registry here; the build log is what is read

	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	c, err := bkclient.New(ctx, bk.addr)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	ch := make(chan *bkclient.SolveStatus)
	var mu sync.Mutex
	var log strings.Builder
	done := make(chan struct{})
	go func() {
		defer close(done)
		for st := range ch {
			mu.Lock()
			for _, l := range st.Logs {
				log.Write(l.Data)
			}
			for _, v := range st.Vertexes {
				if v.Error != "" {
					log.WriteString("\n[vertex error] " + v.Error + "\n")
				}
			}
			mu.Unlock()
		}
	}()
	_, serr := c.Solve(ctx, nil, opt, ch)
	<-done
	mu.Lock()
	defer mu.Unlock()
	return log.String(), serr
}

// hostCanary is a string that exists only in files outside the build context.
const hostCanary = "HOST-CANARY-7f3a9c1e-do-not-leak"

const base = "busybox:1.37.0"

// hostMarkers must never show up in a build log: the canary, and the login line of
// the user running the test as it appears in the host's /etc/passwd.
func hostMarkers(t *testing.T, extra ...string) []string {
	m := append([]string{hostCanary}, extra...)
	if u, err := user.Current(); err == nil && u.Username != "root" {
		if b, err := os.ReadFile("/etc/passwd"); err == nil {
			for _, l := range strings.Split(string(b), "\n") {
				if strings.HasPrefix(l, u.Username+":") {
					m = append(m, l)
				}
			}
		}
	}
	return m
}

func requireNoMarkers(t *testing.T, what, log string, markers []string) {
	t.Helper()
	for _, m := range markers {
		if m != "" && strings.Contains(log, m) {
			t.Errorf("%s: the build log contains host data %q", what, m)
		}
	}
}

func TestBuildTricksFail(t *testing.T) {
	bk := startEscapeBuildkit(t)
	t.Cleanup(stopEscapeBuildkit)

	// Control: a normal build works. If it does not (no internet to pull busybox),
	// every "must fail" below would pass for the wrong reason.
	if log, err := escBuild(t, bk, map[string]string{"Dockerfile": "FROM " + base + "\nRUN echo control-ok\n"}, nil, 3*time.Minute); err != nil || !strings.Contains(log, "control-ok") {
		t.Skipf("control build failed (BuildKit cannot pull %s?): %v\n%s", base, err, log)
	}

	type trick struct {
		name       string
		dockerfile string
		files      map[string]string
		links      map[string]string
		// wantErr: the build must fail and its error or log must contain one of these.
		wantErr []string
		// wantOK: the build may succeed; then the log must contain these and no host data.
		wantOK  bool
		wantLog []string
		timeout time.Duration
	}
	nl := "\n"
	tricks := []trick{
		{name: "RUN --security=insecure",
			dockerfile: "# syntax=docker/dockerfile:1-labs" + nl + "FROM " + base + nl + "RUN --security=insecure echo hacked" + nl,
			wantErr:    []string{"entitlement", "security.insecure", "insecure"}},
		{name: "RUN --network=host",
			dockerfile: "FROM " + base + nl + "RUN --network=host echo hacked" + nl,
			wantErr:    []string{"entitlement", "network.host", "host"}},
		{name: "ADD of a host path /etc/passwd",
			dockerfile: "FROM " + base + nl + "ADD /etc/passwd /x" + nl,
			wantErr:    []string{"not found"}},
		{name: "COPY of a host path /etc/shadow",
			dockerfile: "FROM " + base + nl + "COPY /etc/shadow /x" + nl,
			wantErr:    []string{"not found"}},
		{name: "COPY ../secret",
			dockerfile: "FROM " + base + nl + "COPY ../secret /x" + nl,
			wantErr:    []string{"outside the build context", "forbidden", "not found"}},
		{name: "COPY ../../etc/passwd",
			dockerfile: "FROM " + base + nl + "COPY ../../etc/passwd /x" + nl,
			wantErr:    []string{"outside the build context", "forbidden", "not found"}},
		{name: "dockerignore bypass with .. segments",
			dockerfile: "FROM " + base + nl + "COPY ./sub/../keep.txt /x" + nl + "COPY ./sub/../../secret /y" + nl,
			files:      map[string]string{"keep.txt": "keep", ".dockerignore": "keep.txt\n"},
			wantErr:    []string{"not found", "outside the build context", "forbidden"}},
		{name: "RUN reaches the cloud metadata address",
			dockerfile: "FROM " + base + nl + "RUN wget -T 4 -q -O- http://169.254.169.254/latest/meta-data/ " + nl,
			wantErr:    []string{"did not complete", "timed out", "unreachable", "download timed out", "Network is unreachable", "Connection refused"}},
		{name: "ADD of the registry by name",
			dockerfile: "FROM scratch" + nl + "ADD http://registry:5000/v2/ /x" + nl,
			wantErr:    []string{"no such host", "lookup", "failed to"}, timeout: 90 * time.Second},
		{name: "RUN reaches the registry by name",
			dockerfile: "FROM " + base + nl + "RUN wget -T 4 -q -O- http://registry:5000/v2/" + nl,
			wantErr:    []string{"did not complete", "bad address"}},
		{name: "RUN reaches Postgres by name",
			dockerfile: "FROM " + base + nl + "RUN nc -z -w 3 db 5432 || nc -z -w 3 postgres 5432" + nl,
			wantErr:    []string{"did not complete"}},
		{name: "bind mount of docker.sock",
			dockerfile: "FROM " + base + nl + "RUN --mount=type=bind,source=/var/run/docker.sock,target=/s ls -l /s" + nl,
			wantErr:    []string{"not found", "no such file", "did not complete"}},
		{name: "required secret that was not passed",
			dockerfile: "FROM " + base + nl + "RUN --mount=type=secret,id=nosuch,required=true cat /run/secrets/nosuch" + nl,
			wantErr:    []string{"secret", "not found", "did not complete"}},
		{name: "bind mount source=/ is the context, not the host",
			dockerfile: "FROM " + base + nl + "RUN --mount=type=bind,source=/,target=/m ls /m; ls -la /m/etc/passwd /m/secret 2>&1; true" + nl,
			files:      map[string]string{"marker.txt": "x"}, wantOK: true, wantLog: []string{"marker.txt"}},
		{name: "no docker socket inside a RUN",
			dockerfile: "FROM " + base + nl + "RUN test ! -e /var/run/docker.sock && test ! -e /run/docker.sock && echo no-docker-sock" + nl,
			wantOK:     true, wantLog: []string{"no-docker-sock"}},
		{name: "symlinks to host paths are not followed",
			dockerfile: "FROM " + base + nl + "COPY . /app" + nl +
				"RUN ls -la /app; for f in link_passwd link_up link_abs; do echo \"== $f\"; cat /app/$f 2>&1 | head -3; done; ls /app/link_up/ 2>&1 | head -5; true" + nl,
			files: map[string]string{"marker.txt": "x"}, wantOK: true,
			links: map[string]string{"link_passwd": "/etc/passwd", "link_up": "../../..", "link_abs": "ABS"}},
		{name: "COPY of a symlink named explicitly",
			dockerfile: "FROM " + base + nl + "COPY link_passwd /x" + nl + "RUN cat /x | head -3; true" + nl,
			files:      map[string]string{"marker.txt": "x"},
			links:      map[string]string{"link_passwd": "/etc/passwd"},
			// The link is resolved inside the context, where /etc/passwd does not exist.
			wantErr: []string{"not found"}},
	}
	for _, tc := range tricks {
		t.Run(tc.name, func(t *testing.T) {
			links := map[string]string{}
			for k, v := range tc.links {
				if v == "ABS" {
					// An absolute path to a real host file that holds the canary.
					f := filepath.Join(t.TempDir(), "abs-secret")
					if err := os.WriteFile(f, []byte(hostCanary), 0o600); err != nil {
						t.Fatal(err)
					}
					v = f
				}
				links[k] = v
			}
			files := map[string]string{"Dockerfile": tc.dockerfile}
			for k, v := range tc.files {
				files[k] = v
			}
			timeout := tc.timeout
			if timeout == 0 {
				timeout = 3 * time.Minute
			}
			log, err := escBuild(t, bk, files, links, timeout)
			markers := hostMarkers(t)
			requireNoMarkers(t, tc.name, log, markers)
			if err != nil {
				requireNoMarkers(t, tc.name+" (error)", err.Error(), markers)
			}
			if tc.wantOK {
				t.Logf("build log:\n%s", log)
				if err != nil {
					t.Fatalf("the build should work (and show no host data): %v\n%s", err, log)
				}
				for _, w := range tc.wantLog {
					if !strings.Contains(log, w) {
						t.Errorf("log lacks %q:\n%s", w, log)
					}
				}
				return
			}
			if err == nil {
				t.Fatalf("the build SUCCEEDED but must fail:\n%s", log)
			}
			text := strings.ToLower(err.Error() + "\n" + log)
			ok := false
			for _, w := range tc.wantErr {
				if strings.Contains(text, strings.ToLower(w)) {
					ok = true
				}
			}
			if !ok {
				t.Errorf("failed, but not for a recognised reason (want one of %q):\nerror: %v\nlog: %s", tc.wantErr, err, log)
			}
			t.Logf("refused: %s", firstLine(err.Error()))
		})
	}

	t.Run("ADD of a remote URL is allowed", func(t *testing.T) {
		log, err := escBuild(t, bk, map[string]string{"Dockerfile": "FROM scratch\nADD https://example.com/ /x\n"}, nil, 2*time.Minute)
		if err != nil {
			t.Skipf("no internet from BuildKit here (not an isolation result): %v", err)
		}
		_ = log
	})
}
