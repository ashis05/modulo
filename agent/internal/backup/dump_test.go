package backup

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/ashis05/modulo/agent/internal/dockerx"
	"github.com/ashis05/modulo/contracts"
)

func TestHoldBackDropsTheLastBytes(t *testing.T) {
	for _, chunks := range [][]string{
		{"0123456789abcdefghij0123456789ABCDEFGHIJ0123456789"},
		{"0123456789", "abcdefghij", "0123456789", "ABCDEFGHIJ", "0123456789"},
		{"01234", "56789abcdefghij0123456789ABCDEFGHIJ012", "3456789"},
	} {
		var out bytes.Buffer
		h := &holdBack{w: &out, n: 40}
		for _, c := range chunks {
			if n, err := h.Write([]byte(c)); err != nil || n != len(c) {
				t.Fatalf("write: %d %v", n, err)
			}
		}
		if got := out.String(); got != "0123456789" {
			t.Errorf("chunks %q: kept %q, want the first 10 bytes", chunks, got)
		}
	}
	// Less than n bytes: nothing is passed on.
	var out bytes.Buffer
	h := &holdBack{w: &out, n: 40}
	_, _ = h.Write([]byte("short"))
	if out.Len() != 0 {
		t.Errorf("short input leaked %q", out.String())
	}
}

func dumpSpec(kind string) DumpSpec {
	return DumpSpec{Name: "modulo-bk-test", Kind: kind, Image: "img@sha256:x", User: "70:70", Network: dockerx.NetworkName("p1"),
		Host: "main", Password: "the-db-password-ZZ77", Deadline: time.Minute}
}

func runProducer(t *testing.T, f *dockerx.Fake, s DumpSpec) (string, error) {
	t.Helper()
	p, err := DumpProducer(f, s)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	err = p(context.Background(), &out)
	return out.String(), err
}

func TestDumpProducerExitCodes(t *testing.T) {
	cases := []struct {
		name string
		kind string
		exit int
		out  string
		want string // "" is success
	}{
		{"postgres ok", "postgres", 0, "-- dump", ""},
		{"rls forced", "postgres", exitRLS, "", contracts.BackupErrRlsForced},
		{"unavailable", "postgres", exitUnavailable, "", contracts.BackupErrDbUnavailable},
		{"pg_dump failed", "postgres", 1, "partial", contracts.BackupErrDumpFailed},
		{"exit 0 with nothing", "postgres", 0, "", contracts.BackupErrDumpFailed},
		{"redis empty", "redis", exitEmpty, "", contracts.BackupErrEmpty},
		{"redis only the marker", "redis", 0, strings.Repeat("a", RedisEOFMarkerLen), contracts.BackupErrDumpFailed},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := &dockerx.Fake{OneShotStreamFunc: func(_ context.Context, _ dockerx.FakeOneShot, w io.Writer) (int, error) {
				_, _ = w.Write([]byte(c.out))
				return c.exit, nil
			}}
			_, err := runProducer(t, f, dumpSpec(c.kind))
			if got := CodeOf(err); got != c.want {
				t.Fatalf("code = %q (%v), want %q", got, err, c.want)
			}
			if err != nil && strings.Contains(err.Error(), "the-db-password") {
				t.Errorf("the error holds the password: %v", err)
			}
		})
	}
}

func TestDumpProducerPasswordOnStdinAndSpec(t *testing.T) {
	f := &dockerx.Fake{OneShotStreamFunc: func(_ context.Context, _ dockerx.FakeOneShot, w io.Writer) (int, error) {
		_, _ = w.Write([]byte("data"))
		return 0, nil
	}}
	if _, err := runProducer(t, f, dumpSpec("postgres")); err != nil {
		t.Fatal(err)
	}
	if len(f.OneShotStreamCalls) != 1 {
		t.Fatalf("calls: %d", len(f.OneShotStreamCalls))
	}
	call := f.OneShotStreamCalls[0]
	if string(call.Stdin) != "the-db-password-ZZ77\n" {
		t.Errorf("stdin = %q", call.Stdin)
	}
	if len(call.Spec.Env) != 0 {
		t.Error("the helper has env")
	}
	for _, a := range call.Spec.Cmd {
		if strings.Contains(a, "the-db-password") {
			t.Error("the password is in argv")
		}
	}
	if p := dockerx.DumpHelperHardeningProblems(call.Spec); len(p) != 0 {
		t.Errorf("not hardened: %v", p)
	}
	if call.Spec.Network != dockerx.NetworkName("p1") {
		t.Errorf("network %q", call.Spec.Network)
	}
}

func TestDumpProducerRedisDropsTheMarker(t *testing.T) {
	rdb := strings.Repeat("R", 1000)
	marker := strings.Repeat("m", RedisEOFMarkerLen)
	f := &dockerx.Fake{OneShotStreamFunc: func(_ context.Context, _ dockerx.FakeOneShot, w io.Writer) (int, error) {
		for i := 0; i < len(rdb+marker); i += 77 {
			end := min(i+77, len(rdb+marker))
			_, _ = w.Write([]byte((rdb + marker)[i:end]))
		}
		return 0, nil
	}}
	got, err := runProducer(t, f, dumpSpec("redis"))
	if err != nil || got != rdb {
		t.Fatalf("got %d bytes, err %v; want the %d byte RDB without the marker", len(got), err, len(rdb))
	}
}

func TestDumpProducerWriterFailureAndTimeouts(t *testing.T) {
	boom := errors.New("pipe closed")
	f := &dockerx.Fake{OneShotStreamFunc: func(_ context.Context, _ dockerx.FakeOneShot, w io.Writer) (int, error) {
		_, err := w.Write([]byte("data"))
		return 0, err
	}}
	p, _ := DumpProducer(f, dumpSpec("postgres"))
	err := p(context.Background(), failWriter{boom})
	if !errors.Is(err, dockerx.ErrOneShotWrite) || !errors.Is(err, boom) {
		t.Errorf("a failed writer must come back as ErrOneShotWrite wrapping its error: %v", err)
	}

	f = &dockerx.Fake{OneShotStreamFunc: func(_ context.Context, _ dockerx.FakeOneShot, _ io.Writer) (int, error) {
		return 0, dockerx.ErrOneShotDeadline
	}}
	if _, err := runProducer(t, f, dumpSpec("postgres")); CodeOf(err) != contracts.BackupErrTimeout {
		t.Errorf("deadline: %v", err)
	}
	f = &dockerx.Fake{OneShotStreamFunc: func(_ context.Context, _ dockerx.FakeOneShot, _ io.Writer) (int, error) {
		return 0, dockerx.ErrOneShotNotStarted
	}}
	if _, err := runProducer(t, f, dumpSpec("postgres")); CodeOf(err) != contracts.BackupErrDbUnavailable {
		t.Errorf("not started: %v", err)
	}
	// An unknown kind never runs a helper.
	if _, err := DumpProducer(&dockerx.Fake{}, dumpSpec("mysql")); err == nil {
		t.Error("an unknown kind was accepted")
	}
}

type failWriter struct{ err error }

func (f failWriter) Write([]byte) (int, error) { return 0, f.err }

func TestDatabaseSlotIsStableAndInsideTheWindow(t *testing.T) {
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	seen := map[time.Time]bool{}
	for i := range 50 {
		id := "00000000-0000-0000-0000-0000000000" + string(rune('a'+i%26)) + string(rune('a'+i/26))
		slot := DatabaseSlot(now, id)
		start := LastSlot(slot, SlotHour, SlotMinute)
		if off := slot.Sub(start); off < 0 || off >= SlotWindow {
			t.Fatalf("%s: slot %v is %v after the window start", id, slot, off)
		}
		if again := DatabaseSlot(now.Add(7*time.Minute), id); !again.Equal(slot) {
			t.Fatalf("%s: slot moved: %v -> %v", id, slot, again)
		}
		if slot.After(now) {
			t.Fatalf("%s: slot %v is in the future", id, slot)
		}
		seen[slot] = true
	}
	if len(seen) < 40 {
		t.Errorf("50 ids share only %d distinct slots", len(seen))
	}
	// After 20:30 the same day the slot is today's; before, yesterday's.
	id := "11111111-1111-1111-1111-111111111111"
	late := time.Date(2026, 12, 11, 23, 59, 0, 0, time.UTC)
	if s := DatabaseSlot(late, id); s.Day() != 11 {
		t.Errorf("late slot %v", s)
	}
	if s := DatabaseSlot(time.Date(2026, 12, 11, 20, 31, 0, 0, time.UTC), id); s.After(time.Date(2026, 12, 11, 20, 31, 0, 0, time.UTC)) {
		t.Errorf("slot in the future: %v", s)
	}
}
