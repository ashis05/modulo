//go:build integration

package deploy

import (
	"bytes"
	"context"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/ashis05/modulo/agent/internal/config"
	"github.com/ashis05/modulo/agent/internal/dockerx"
)

// buildImage builds a throwaway local image from a Dockerfile on stdin and
// removes it at the end.
func buildImage(t *testing.T, tag, dockerfile string) {
	t.Helper()
	cmd := exec.Command("docker", "build", "-q", "-t", tag, "-")
	cmd.Stdin = strings.NewReader(dockerfile)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Skipf("cannot build %s: %v\n%s", tag, err, bytes.TrimSpace(out))
	}
	t.Cleanup(func() { _ = exec.Command("docker", "rmi", "-f", tag).Run() })
}

// Reads real images' /etc/passwd and /etc/group with the real client (a created,
// never-started container) and resolves their USER the way the deploy does.
func TestResolveAppUserAgainstRealImages(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	dk, err := dockerx.New()
	if err != nil {
		t.Skip("no docker client:", err)
	}
	defer dk.Close()
	if err := dk.Ping(ctx); err != nil {
		t.Skip("no docker daemon:", err)
	}
	if _, err := dk.InspectImageUser(ctx, ProbeImage); err != nil {
		if err := dk.PullImage(ctx, ProbeImage, dockerx.PullAuth{Password: config.NewSecret("")}); err != nil {
			t.Skip("cannot pull busybox:", err)
		}
	}
	base := "FROM " + ProbeImage + "\n"
	cases := []struct {
		tag, dockerfile string
		want            string // "" = refused
	}{
		{"modulo-user-test:plain", base, "1000:1000"},
		{"modulo-user-test:plus0", base + "USER +0\n", "1000:1000"},
		{"modulo-user-test:minus0", base + "USER -0:-0\n", "1000:1000"},
		{"modulo-user-test:toor", base + "RUN echo 'toor:x:0:0::/:/bin/sh' >> /etc/passwd\nUSER toor\n", ""},
		{"modulo-user-test:ghost", base + "USER ghost\n", ""},
		{"modulo-user-test:nobody", base + "USER nobody\n", "65534:65534"},
		{"modulo-user-test:numeric", base + "USER 1234:0\n", "1234:0"},
		{"modulo-user-test:symlink", base + "RUN mv /etc/passwd /etc/passwd.real && ln -s passwd.real /etc/passwd && echo 'app:x:4321:4321::/:/bin/sh' >> /etc/passwd.real\nUSER app\n", "4321:4321"},
		{"modulo-user-test:numname", base + "RUN echo '1000:x:0:0::/:/bin/sh' >> /etc/passwd\nUSER 1000\n", ""},
		{"modulo-user-test:scratch", "FROM scratch\nUSER 65532:65532\nLABEL a=b\n", "65532:65532"},
	}
	for _, c := range cases {
		buildImage(t, c.tag, c.dockerfile)
		imageUser, err := dk.InspectImageUser(ctx, c.tag)
		if err != nil {
			t.Fatalf("%s: %v", c.tag, err)
		}
		passwd, group, err := dk.ImageAccounts(ctx, c.tag)
		if err != nil {
			t.Fatalf("%s: ImageAccounts: %v", c.tag, err)
		}
		got, err := ResolveAppUser(imageUser, passwd, group)
		switch {
		case c.want == "" && err == nil:
			t.Errorf("%s (USER %q): resolved to %q, want a refusal", c.tag, imageUser, got)
		case c.want != "" && (err != nil || got != c.want):
			t.Errorf("%s (USER %q): got %q, %v; want %q", c.tag, imageUser, got, err, c.want)
		}
	}
	// The reader containers are gone.
	out, _ := exec.Command("docker", "ps", "-a", "-q", "--no-trunc", "--filter", "status=created", "--format", "{{.Command}}").Output()
	if bytes.Contains(out, []byte("modulo-never-started")) {
		t.Errorf("a reader container was left behind: %s", out)
	}
}
