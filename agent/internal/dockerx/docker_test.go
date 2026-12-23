package dockerx

import (
	"errors"
	"strings"
	"testing"
)

func TestScrubHidesThePassword(t *testing.T) {
	err := errors.New("pull failed: unauthorized: hunter2-secret for user")
	got := scrub(err, "hunter2-secret").Error()
	if strings.Contains(got, "hunter2-secret") || !strings.Contains(got, "[redacted]") {
		t.Fatalf("scrub = %q", got)
	}
	if scrub(err, "") != err {
		t.Fatal("an empty secret must leave the error alone")
	}
}

func TestLimitedBufferKeepsTheFirstBytes(t *testing.T) {
	var b limitedBuffer
	chunk := strings.Repeat("x", 40<<10)
	for range 3 {
		if n, _ := b.Write([]byte(chunk)); n != len(chunk) {
			t.Fatalf("Write reported %d, want the full length", n)
		}
	}
	if got := len(b.String()); got != maxLogBytes {
		t.Fatalf("kept %d bytes, want %d", got, maxLogBytes)
	}
}
