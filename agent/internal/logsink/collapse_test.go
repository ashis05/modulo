package logsink

import (
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

// "Progress: resolved N, reused ..." has no percentage or bar, so it is NOT
// collapsed; that is deliberate (it is real information, and low volume).
func TestCollapseFixture(t *testing.T) {
	raw, err := os.ReadFile("testdata/progress.txt")
	if err != nil {
		t.Fatal(err)
	}
	st := &memStore{}
	s := New(st, uuid.New(), Options{Interval: time.Hour})
	for _, l := range strings.Split(strings.TrimRight(string(raw), "\n"), "\n") {
		s.Write(l)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, l := range st.all() {
		got = append(got, l.Text)
	}
	want := []string{
		"#1 [railpack] install: mise install node@22",
		"mise node@22.11.0 download node-v22.11.0-linux-x64.tar.xz   28.5MiB/28.5MiB  100%", // only the last redraw
		"mise node@22.11.0 extract node-v22.11.0-linux-x64.tar.xz",
		"mise npm:pnpm@9.12.0 [####################]", // only the last bar
		// error lines are never dropped, even with a percentage in them
		"mise ERROR failed to download https://example.test/x.tar.gz: 503 at 40%",
		"mise ERROR failed to download https://example.test/x.tar.gz: 503 at 80%",
		"Progress: resolved 1, reused 0, downloaded 0, added 0",
		"Progress: resolved 120, reused 80, downloaded 12, added 0",
		"Progress: resolved 300, reused 200, downloaded 40, added 0",
		"Done in 14.2s",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("got:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	for i, l := range st.all() {
		if l.Seq != int32(i) {
			t.Fatalf("seq gap at %d", i)
		}
	}
}

func TestCollapseSeparatesDifferentSteps(t *testing.T) {
	var c Collapser
	now := time.Unix(0, 0)
	var out []string
	for _, l := range []string{
		"download a.tar 10%", "download a.tar 50%", "download b.tar 20%", "download b.tar 90%", "done",
	} {
		out = append(out, c.Push(l, now)...)
	}
	if l, ok := c.Release(now, true); ok {
		out = append(out, l)
	}
	want := "download a.tar 50%|download b.tar 90%|done"
	if strings.Join(out, "|") != want {
		t.Errorf("got %v", out)
	}
}

func TestCollapseReleasesAfterHoldFor(t *testing.T) {
	var c Collapser
	t0 := time.Unix(100, 0)
	c.Push("download x 10%", t0)
	if _, ok := c.Release(t0.Add(HoldFor-time.Millisecond), false); ok {
		t.Error("released too early")
	}
	if l, ok := c.Release(t0.Add(HoldFor), false); !ok || l != "download x 10%" {
		t.Errorf("not released after HoldFor: %q %v", l, ok)
	}
}

func TestCollapseDoesNotTouchOrdinaryLines(t *testing.T) {
	var c Collapser
	for _, l := range []string{"Step 3/10 : RUN make", "compiled 100 files", "version 1.2.3 installed", "warning: 50% of disk used"} {
		if out := c.Push(l, time.Now()); len(out) != 1 || out[0] != l {
			t.Errorf("%q was altered or held: %v", l, out)
		}
	}
}
