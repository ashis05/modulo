//go:build integration

package deploy

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/ashis05/modulo/agent/internal/config"
	"github.com/ashis05/modulo/agent/internal/dockerx"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
)

// Runs the real probe script, in the real hardened probe container, against
// a real app container on a real project network. Needs a Docker daemon (and
// the pinned busybox, pulled once); it cleans up everything it creates.
func TestProbeScriptAgainstRealDocker(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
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
			t.Skip("cannot pull the probe image:", err)
		}
	}

	d := testDeployment()
	d.DeploymentID = uuid.New()
	d.ProjectID = uuid.New()
	d.ImageRef = ProbeImage // the app is busybox too
	d.HealthTimeoutSeconds = 10
	net := dockerx.NetworkName(d.ProjectID.String())
	app := ContainerName(d.AppSlug, d.DeploymentID)
	t.Cleanup(func() {
		bg := context.Background()
		_ = dk.Remove(bg, app)
		_ = dk.Remove(bg, ProbeName(d.DeploymentID))
		_ = dk.RemoveNetwork(bg, net)
	})
	if _, err := dk.EnsureNetwork(ctx, dockerx.NetworkSpec{ProjectID: d.ProjectID.String(), SubnetIndex: 240 + int(time.Now().UnixNano()%14)}); err != nil {
		t.Fatal(err)
	}
	spec := BuildSpec(d, nil, "")
	spec.Cmd = []string{"sh", "-c", `echo ok > /tmp/health; httpd -p 8080 -h /tmp; exec nc -lk -p 8081 -e sh -c 'printf "HTTP/1.1 302 Found\r\nLocation: /x\r\n\r\n"'`}
	spec.Tmpfs = map[string]string{"/tmp": "size=1m,nosuid,nodev,mode=1777"}
	if _, err := dk.CreateAndStart(ctx, spec); err != nil {
		t.Fatal(err)
	}
	time.Sleep(time.Second)

	probe := func(port int32, path string) (int, string) {
		d.Port = port
		d.HealthPath = pgtype.Text{String: path, Valid: path != ""}
		ps, err := ProbeSpec(d, app)
		if err != nil {
			t.Fatal(err)
		}
		if p := dockerx.HardeningProblems(ps, false); len(p) > 0 {
			t.Fatalf("probe not hardened: %v", p)
		}
		code, logs, err := dk.RunProbe(ctx, ps)
		if err != nil {
			t.Fatal(err)
		}
		return code, logs
	}

	if code, logs := probe(8080, ""); code != 0 || !strings.Contains(logs, "2 of 2 in a row") {
		t.Fatalf("tcp probe = %d\n%s", code, logs)
	}
	if code, logs := probe(8080, "/health"); code != 0 || !strings.Contains(logs, "GET /health -> 200") {
		t.Fatalf("http 200 probe = %d\n%s", code, logs)
	}
	if code, logs := probe(8081, "/"); code != 0 || !strings.Contains(logs, "-> 302") {
		t.Fatalf("a redirect must count as healthy (and not be followed) = %d\n%s", code, logs)
	}
	if code, logs := probe(8080, "/missing"); code != 1 || !strings.Contains(logs, "-> 404") || !strings.Contains(logs, "gave up after 10s") {
		t.Fatalf("a 404 must fail the check = %d\n%s", code, logs)
	}
	if code, logs := probe(9999, ""); code != 1 || !strings.Contains(logs, "tcp connect failed") {
		t.Fatalf("a closed port must fail the check = %d\n%s", code, logs)
	}
}

// nodeImage is a pinned Node, the server whose handling of a half-closed
// connection made the probe fail healthy apps.
const nodeImage = "node@sha256:83d923b3c7447fd998cbada9d918d67f64efc7375a104f4ce681f0e8cd496400"

// A Node HTTP server that answers late must pass, and one that accepts and
// never answers must fail at the deadline.
func TestProbeScriptWaitsForASlowReply(t *testing.T) {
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
	for _, image := range []string{ProbeImage, nodeImage} {
		if _, err := dk.InspectImageUser(ctx, image); err != nil {
			if err := dk.PullImage(ctx, image, dockerx.PullAuth{Password: config.NewSecret("")}); err != nil {
				t.Skipf("cannot pull %s: %v", image, err)
			}
		}
	}

	d := testDeployment()
	d.DeploymentID = uuid.New()
	d.ProjectID = uuid.New()
	d.ImageRef = nodeImage
	d.HealthTimeoutSeconds = 10
	net := dockerx.NetworkName(d.ProjectID.String())
	app := ContainerName(d.AppSlug, d.DeploymentID)
	t.Cleanup(func() {
		bg := context.Background()
		_ = dk.Remove(bg, app)
		_ = dk.Remove(bg, ProbeName(d.DeploymentID))
		_ = dk.RemoveNetwork(bg, net)
	})
	if _, err := dk.EnsureNetwork(ctx, dockerx.NetworkSpec{ProjectID: d.ProjectID.String(), SubnetIndex: 225 + int(time.Now().UnixNano()%14)}); err != nil {
		t.Fatal(err)
	}
	spec := BuildSpec(d, nil, "")
	spec.Cmd = []string{"node", "-e", `const http = require('http'), net = require('net');
http.createServer((q, r) => setTimeout(() => r.end('ok'), 50)).listen(8080);
net.createServer((s) => { s.on('data', () => {}); s.on('error', () => {}); }).listen(8081);`}
	if _, err := dk.CreateAndStart(ctx, spec); err != nil {
		t.Fatal(err)
	}
	time.Sleep(2 * time.Second)

	probe := func(port int32) (int, string, time.Duration) {
		d.Port = port
		d.HealthPath = pgtype.Text{String: "/health", Valid: true}
		ps, err := ProbeSpec(d, app)
		if err != nil {
			t.Fatal(err)
		}
		start := time.Now()
		code, logs, err := dk.RunProbe(ctx, ps)
		if err != nil {
			t.Fatal(err)
		}
		return code, logs, time.Since(start)
	}

	if code, logs, _ := probe(8080); code != 0 || !strings.Contains(logs, "GET /health -> 200 (2 of 2 in a row)") {
		t.Fatalf("a reply delayed by 50 ms must pass = %d\n%s", code, logs)
	}
	// 10 s of probing, plus the last attempt (3 s) and container start and stop.
	code, logs, took := probe(8081)
	if code != 1 || !strings.Contains(logs, "GET /health -> no response") || !strings.Contains(logs, "gave up after 10s") {
		t.Fatalf("a server that never replies must fail the check = %d\n%s", code, logs)
	}
	if strings.Contains(logs, "Terminated") || took > 25*time.Second {
		t.Fatalf("hung attempts: took %s\n%s", took, logs)
	}
}
