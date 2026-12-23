package snapshot

import (
	"bytes"
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"
)

func TestCheckDir(t *testing.T) {
	for _, ok := range []string{"/var/lib/modulo/snapshots", "/tmp/x"} {
		if err := checkDir(ok); err != nil {
			t.Errorf("%q refused: %v", ok, err)
		}
	}
	for _, bad := range []string{"", "snapshots", "./snaps", "/", "/var/lib/../etc", "/a/b/..", "/a\x00b"} {
		if err := checkDir(bad); !errors.Is(err, ErrBadDir) {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestPathInStaysInside(t *testing.T) {
	dir := "/var/lib/modulo/snapshots"
	id := uuid.NewString()
	for _, name := range []string{id + ".dump.age", id + ".dump.age.tmp"} {
		p, err := pathIn(dir, name)
		if err != nil || p != dir+"/"+name {
			t.Errorf("%s: %q %v", name, p, err)
		}
	}
	for _, name := range []string{
		"", "../" + id + ".dump.age", id + "/../x.dump.age", "/etc/passwd", id + ".dump", id + ".dump.age.bak",
		strings.ToUpper(id) + ".dump.age", "x/" + id + ".dump.age", id + ".dump.age\x00", "notes.txt", ".." + "/" + "..",
	} {
		if _, err := pathIn(dir, name); !errors.Is(err, ErrBadName) {
			t.Errorf("%q accepted", name)
		}
	}
	if _, err := pathIn("/var/lib/../etc", id+".dump.age"); !errors.Is(err, ErrBadDir) {
		t.Error("a dir with .. was accepted")
	}
}

func TestCapWriter(t *testing.T) {
	var out bytes.Buffer
	c := &capWriter{w: &out, max: 10}
	if _, err := c.Write([]byte("0123456")); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Write([]byte("0123")); !errors.Is(err, errTooLarge) {
		t.Fatalf("want errTooLarge, got %v", err)
	}
	if out.Len() != 7 || c.n != 7 {
		t.Fatalf("counted %d wrote %d", c.n, out.Len())
	}
	if _, err := c.Write([]byte("012")); err != nil { // exactly at the cap is fine
		t.Fatal(err)
	}
}

func TestResultLines(t *testing.T) {
	id := uuid.New()
	for _, tt := range []struct {
		r    Result
		want string
	}{
		{Result{ID: id, DatabaseSlug: "main", Bytes: 12_300_000}, "Snapshot of main taken (12.3 MB)"},
		{Result{DatabaseSlug: "main", Skip: SkipTooLarge, MaxBytes: 2 << 30}, "Snapshot of main skipped: the database is larger than 2.1 GB"},
		{Result{DatabaseSlug: "main", Skip: SkipBudget}, "Snapshot of main skipped: the snapshot storage is full"},
		{Result{DatabaseSlug: "cache", Skip: SkipNotPostgres}, "Snapshot of cache skipped: not a Postgres database"},
	} {
		if got := tt.r.Line(); got != tt.want {
			t.Errorf("got %q want %q", got, tt.want)
		}
	}
	if (Result{ID: id}).Ready() != true || (Result{ID: id, Skip: SkipBudget}).Ready() || (Result{}).Ready() {
		t.Error("Ready is wrong")
	}
	if HumanBytes(999) != "999 B" || HumanBytes(1500) != "1.5 kB" {
		t.Errorf("HumanBytes: %s %s", HumanBytes(999), HumanBytes(1500))
	}
}

func TestErrorTextIsTheCode(t *testing.T) {
	e := fail("dump_failed")
	if !errors.Is(e, &Error{Code: "dump_failed"}) || errors.Is(e, &Error{Code: "timeout"}) {
		t.Fatal("Is by code is wrong")
	}
	if strings.Contains(e.Error(), "password") {
		t.Fatal("text")
	}
}
