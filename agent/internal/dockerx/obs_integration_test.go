//go:build integration

package dockerx_test

import (
	"context"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/ashis05/modulo/agent/internal/config"
	"github.com/ashis05/modulo/agent/internal/dockerx"
)

// Against a real daemon. Every container is named obstest-*, has
// no published port and a small memory limit, and is removed afterwards.

func obsDocker(t *testing.T) (*dockerx.Client, context.Context) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	t.Cleanup(cancel)
	d, err := dockerx.New()
	if err != nil {
		t.Skip("no docker client:", err)
	}
	t.Cleanup(func() { _ = d.Close() })
	if err := d.Ping(ctx); err != nil {
		t.Skip("no docker daemon:", err)
	}
	if err := d.PullImage(ctx, busybox, dockerx.PullAuth{Password: config.NewSecret("")}); err != nil {
		t.Skip("cannot pull busybox:", err)
	}
	return d, ctx
}

func obsName(kind string) string {
	return fmt.Sprintf("obstest-%s-%06x", kind, rand.IntN(1<<24))
}

// obsRun starts a hardened busybox container running sh -c script. Memory is in MB.
func obsRun(t *testing.T, ctx context.Context, d *dockerx.Client, name, script string, memMB int64, env []string, mod func(*dockerx.ContainerSpec)) {
	t.Helper()
	spec := dockerx.ContainerSpec{
		Name: name, Image: busybox, Cmd: []string{"sh", "-c", script}, User: "65534:65534",
		CapDrop: []string{"ALL"}, NoNewPrivileges: true, ReadOnly: true,
		PidsLimit: 32, Memory: memMB << 20, NanoCPUs: 200_000_000, Env: env,
		Labels:    map[string]string{"modulo.test": "obs"},
		LogConfig: dockerx.LogConfig{Type: "json-file", Config: map[string]string{"max-size": "8m", "max-file": "1"}},
	}
	if mod != nil {
		mod(&spec)
	}
	t.Cleanup(func() { _ = d.Remove(context.Background(), name) })
	if _, err := d.CreateAndStart(ctx, spec); err != nil {
		t.Fatal(err)
	}
}

func waitExit(t *testing.T, ctx context.Context, d *dockerx.Client, name string) dockerx.RestartInfo {
	t.Helper()
	for end := time.Now().Add(60 * time.Second); time.Now().Before(end); time.Sleep(200 * time.Millisecond) {
		if ri, err := d.InspectRestart(ctx, name); err == nil && ri.Exists && !ri.Running && !ri.FinishedAt.IsZero() {
			return ri
		}
	}
	t.Fatalf("%s did not exit", name)
	return dockerx.RestartInfo{}
}

func drain(t *testing.T, lines <-chan dockerx.LogLine, errs <-chan error) []dockerx.LogLine {
	t.Helper()
	var out []dockerx.LogLine
	timeout := time.After(60 * time.Second)
	for {
		select {
		case l, ok := <-lines:
			if !ok {
				select {
				case err := <-errs:
					t.Fatalf("follow failed: %v", err)
				default:
				}
				return out
			}
			out = append(out, l)
		case <-timeout:
			t.Fatal("the follow did not end")
		}
	}
}

func TestFollowLogsPrintsAndEnds(t *testing.T) {
	d, ctx := obsDocker(t)
	name := obsName("print")
	obsRun(t, ctx, d, name, `echo to-out; echo to-err >&2; printf 'no newline at the end'`, 32, nil, nil)
	waitExit(t, ctx, d, name)
	lines, errs := d.FollowLogs(ctx, name, time.Time{}, -1)
	got := drain(t, lines, errs)
	var texts []string
	for _, l := range got {
		texts = append(texts, l.Stream+":"+l.Text)
		if l.TS.IsZero() || l.Truncated {
			t.Fatalf("%+v", l)
		}
	}
	// stdout and stderr are separate streams: order between them is not fixed.
	want := map[string]bool{"stdout:to-out": true, "stderr:to-err": true, "stdout:no newline at the end": true}
	if len(got) != 3 {
		t.Fatalf("got %q", texts)
	}
	for _, s := range texts {
		if !want[s] {
			t.Fatalf("unexpected %q in %q", s, texts)
		}
	}
	// tail 1 gives at most one line (the daemon counts parts, so the first piece
	// of each stream is dropped when the window may begin mid-line); tail 0 none.
	lines, errs = d.FollowLogs(ctx, name, time.Time{}, 1)
	if got := drain(t, lines, errs); len(got) > 1 {
		t.Fatalf("tail 1 gave %d lines", len(got))
	}
	lines, errs = d.FollowLogs(ctx, name, time.Time{}, 0)
	if got := drain(t, lines, errs); len(got) != 0 {
		t.Fatalf("tail 0 gave %d lines", len(got))
	}
}

// A line over 16 KB arrives as several messages with a timestamp before each.
// The secret sits across the 16384 boundary; after joining it is whole again.
func TestFollowLogsJoinsDockerPartsAndRedactsAcrossTheBoundary(t *testing.T) {
	d, ctx := obsDocker(t)
	name := obsName("long")
	secret := "SeCrEt-ThatCrosses-16384-Boundary"
	line := strings.Repeat("a", 16384-12) + secret + strings.Repeat("b", 30000)
	obsRun(t, ctx, d, name, `echo "$LINE"; echo second`, 32, []string{"LINE=" + line}, nil)
	waitExit(t, ctx, d, name)
	lines, errs := d.FollowLogs(ctx, name, time.Time{}, -1)
	got := drain(t, lines, errs)
	if len(got) != 2 {
		t.Fatalf("got %d lines, want 2 (the long one joined, and the next)", len(got))
	}
	if got[0].Text != line {
		t.Fatalf("the parts were not joined: len %d, want %d", len(got[0].Text), len(line))
	}
	if !strings.Contains(got[0].Text, secret) || got[1].Text != "second" {
		t.Fatal("the secret is not whole in the joined line, or the next line is wrong")
	}
}

func TestFollowLogsCutsAMegabyteLineAtTheRawCap(t *testing.T) {
	d, ctx := obsDocker(t)
	name := obsName("mb")
	obsRun(t, ctx, d, name, `head -c 1048576 /dev/zero | tr '\0' x; echo; echo after`, 32, nil, nil)
	waitExit(t, ctx, d, name)
	lines, errs := d.FollowLogs(ctx, name, time.Time{}, -1)
	got := drain(t, lines, errs)
	if len(got) != 2 || len(got[0].Text) != dockerx.LogLineRawMax || !got[0].Truncated || got[1].Text != "after" || got[1].Truncated {
		var sizes []int
		for _, l := range got {
			sizes = append(sizes, len(l.Text))
		}
		t.Fatalf("lines %v", sizes)
	}
}

func TestFollowLogsEndsWhenTheContainerIsRemovedAndWhenCancelled(t *testing.T) {
	d, ctx := obsDocker(t)
	name := obsName("live")
	obsRun(t, ctx, d, name, `while true; do echo tick; sleep 0.2; done`, 32, nil, nil)

	// Removed: the stream ends by itself.
	lines, errs := d.FollowLogs(ctx, name, time.Time{}, 0)
	select {
	case l := <-lines:
		if l.Text != "tick" || l.Stream != "stdout" {
			t.Fatalf("%+v", l)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("no live line")
	}
	if err := d.Remove(ctx, name); err != nil {
		t.Fatal(err)
	}
	ended := make(chan struct{})
	go func() {
		for range lines {
		}
		close(ended)
	}()
	select {
	case <-ended:
	case <-time.After(15 * time.Second):
		t.Fatal("the follow did not end after the container was removed")
	}
	select {
	case err := <-errs:
		t.Fatalf("a removal is a clean end, got %v", err)
	default:
	}

	// A stream that never ends is stopped by the context.
	name2 := obsName("live")
	obsRun(t, ctx, d, name2, `while true; do echo tick; sleep 0.2; done`, 32, nil, nil)
	cctx, cancel := context.WithCancel(ctx)
	lines, _ = d.FollowLogs(cctx, name2, time.Time{}, 0)
	<-lines
	cancel()
	end := make(chan struct{})
	go func() {
		for range lines {
		}
		close(end)
	}()
	select {
	case <-end:
	case <-time.After(10 * time.Second):
		t.Fatal("cancel did not end the follow")
	}
}

func nextEvent(t *testing.T, evs <-chan dockerx.ContainerEvent, name string, actions ...string) dockerx.ContainerEvent {
	t.Helper()
	timeout := time.After(60 * time.Second)
	for {
		select {
		case ev, ok := <-evs:
			if !ok {
				t.Fatal("the event stream closed")
			}
			if ev.Name != name {
				continue
			}
			for _, a := range actions {
				if ev.Action == a {
					return ev
				}
			}
		case <-timeout:
			t.Fatalf("no %v event for %s", actions, name)
		}
	}
}

func TestWatchEventsExitCodeOOMKillAndStop(t *testing.T) {
	d, ctx := obsDocker(t)
	wctx, cancel := context.WithCancel(ctx)
	defer cancel()
	evs, _ := d.WatchContainerEvents(wctx, map[string]string{"modulo.test": "obs"})

	// A plain exit: die with the exit code, no kill before it.
	exit := obsName("exit")
	obsRun(t, ctx, d, exit, `echo bye; exit 7`, 32, nil, nil)
	ev := nextEvent(t, evs, exit, "die", "kill")
	if ev.Action != "die" || ev.ExitCode == nil || *ev.ExitCode != 7 || ev.Labels["modulo.test"] != "obs" || ev.ID == "" {
		t.Fatalf("%+v", ev)
	}
	ri, err := d.InspectRestart(ctx, exit)
	if err != nil || !ri.Exists || ri.ExitCode != 7 || ri.OOMKilled || ri.Running || ri.FinishedAt.IsZero() {
		t.Fatalf("%+v %v", ri, err)
	}

	// Out of memory: an oom event, then die with 137, and the inspect says so.
	oom := obsName("oom")
	obsRun(t, ctx, d, oom, `sh -c 'a=x; while :; do a="$a$a"; done'; sleep 1; exit 137`, 16, nil, nil)
	ev = nextEvent(t, evs, oom, "oom", "die")
	if ev.Action != "oom" {
		t.Fatalf("the oom event must come before die, got %q", ev.Action)
	}
	ev = nextEvent(t, evs, oom, "die")
	if ev.ExitCode == nil || *ev.ExitCode != 137 {
		t.Fatalf("%+v", ev)
	}
	if ri, _ := d.InspectRestart(ctx, oom); !ri.OOMKilled {
		t.Fatal("inspect must say OOMKilled")
	}

	// docker kill and docker stop emit kill first, then die.
	killed := obsName("kill")
	obsRun(t, ctx, d, killed, `sleep 300`, 32, nil, nil)
	time.Sleep(500 * time.Millisecond)
	if out, err := exec.Command("docker", "kill", killed).CombinedOutput(); err != nil {
		t.Fatalf("docker kill: %v %s", err, out)
	}
	ev = nextEvent(t, evs, killed, "kill", "die")
	if ev.Action != "kill" || ev.Signal != "9" {
		t.Fatalf("%+v", ev)
	}
	if ev = nextEvent(t, evs, killed, "die"); ev.ExitCode == nil || *ev.ExitCode != 137 {
		t.Fatalf("%+v", ev)
	}

	stopped := obsName("stop")
	obsRun(t, ctx, d, stopped, `trap 'exit 0' TERM; while true; do sleep 1; done`, 32, nil, nil)
	time.Sleep(500 * time.Millisecond)
	if err := d.Stop(ctx, stopped, 5*time.Second); err != nil {
		t.Fatal(err)
	}
	ev = nextEvent(t, evs, stopped, "kill", "die")
	if ev.Action != "kill" || ev.Signal != "15" {
		t.Fatalf("a stop must emit kill (15) before die: %+v", ev)
	}
	nextEvent(t, evs, stopped, "die")

	// A missing container is not an error.
	if ri, err := d.InspectRestart(ctx, "obstest-no-such-container"); err != nil || ri.Exists {
		t.Fatalf("%+v %v", ri, err)
	}
}

func TestDiskUsageMatchesTheDaemon(t *testing.T) {
	d, ctx := obsDocker(t)
	// The daemon's own answer, straight from the socket (exact numbers).
	ask := func(query string, into any) {
		raw, err := exec.Command("curl", "-s", "--unix-socket", "/var/run/docker.sock", "http://localhost/system/df?"+query).Output()
		if err != nil {
			t.Skip("cannot ask the daemon directly:", err)
		}
		if err := json.Unmarshal(raw, into); err != nil {
			t.Skip("the daemon's df is in another form on this API version")
		}
	}
	var img struct{ LayersSize int64 }
	var vol struct {
		VolumeUsage struct {
			TotalSize int64
			Items     []struct {
				Name      string
				UsageData *struct{ Size int64 }
			}
		}
	}
	// The daemon changes between our two reads (a running database grows, an
	// image is pulled by another test), so read the pair again a few times and
	// pass if one pair agrees; the failure shown is the last pair's.
	var lastErr string
	for attempt := 0; attempt < 5; attempt++ {
		img.LayersSize, vol.VolumeUsage.TotalSize, vol.VolumeUsage.Items = 0, 0, nil
		ask("type=image", &img)
		ask("type=volume&verbose=1", &vol)
		if img.LayersSize == 0 {
			t.Skip("no images")
		}
		got, err := d.DiskUsage(ctx)
		if err != nil {
			t.Fatal(err)
		}
		lastErr = diskUsageMismatch(got, img.LayersSize, vol.VolumeUsage.TotalSize, vol.VolumeUsage.Items)
		if lastErr == "" {
			return
		}
		time.Sleep(time.Second)
	}
	t.Fatal(lastErr)
}

type dfVolume = struct {
	Name      string
	UsageData *struct{ Size int64 }
}

func diskUsageMismatch(got dockerx.DiskUsage, layers, total int64, items []dfVolume) string {
	if got.ImagesBytes <= 0 || got.ImagesBytes != layers {
		return fmt.Sprintf("images %d, docker says %d", got.ImagesBytes, layers)
	}
	for _, v := range items {
		if v.UsageData != nil && v.UsageData.Size >= 0 {
			if !near(got.VolumeBytes[v.Name], v.UsageData.Size) {
				return fmt.Sprintf("volume %s: %d, docker says %d", v.Name, got.VolumeBytes[v.Name], v.UsageData.Size)
			}
		}
	}
	if !near(got.VolumesBytes, total) {
		return fmt.Sprintf("volumes %d, docker says %d", got.VolumesBytes, total)
	}
	return ""
}

// near: a volume in use (a running database) grows between the two calls, so the
// numbers must agree within 25 MiB or 15 percent. Images are compared exactly.
func near(a, b int64) bool {
	d := a - b
	if d < 0 {
		d = -d
	}
	return d <= 25<<20 || d*100 <= 15*max(a, b)
}
