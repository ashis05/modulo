package backup

import (
	"bytes"
	"crypto/rand"
	"errors"
	"io"
	"strings"
	"testing"

	"filippo.io/age"
	"github.com/ashis05/modulo/contracts"
)

func newKey(t *testing.T) *age.X25519Identity {
	t.Helper()
	id, err := age.GenerateX25519Identity()
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func encrypt(t *testing.T, rec age.Recipient, plain []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	w, err := EncryptTo(&buf, rec)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(plain); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestAgeRoundTrip(t *testing.T) {
	id := newKey(t)
	rec, err := ParseRecipient(id.Recipient().String())
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range []int{0, 1, 65535, 65536, 65537, 3 << 20} {
		plain := make([]byte, n)
		_, _ = rand.Read(plain)
		ct := encrypt(t, rec, plain)
		if n >= 16 && bytes.Contains(ct, plain[:min(n, 64)]) {
			t.Fatalf("n=%d: plaintext visible in the ciphertext", n)
		}
		r, err := DecryptFrom(bytes.NewReader(ct), id)
		if err != nil {
			t.Fatal(err)
		}
		got, err := io.ReadAll(r)
		if err != nil || !bytes.Equal(got, plain) {
			t.Fatalf("n=%d: round trip failed: %v", n, err)
		}
	}
}

func TestAgeWrongKey(t *testing.T) {
	ct := encrypt(t, newKey(t).Recipient(), []byte("secret data"))
	_, err := DecryptFrom(bytes.NewReader(ct), newKey(t))
	if CodeOf(err) != contracts.BackupErrKeyMismatch {
		t.Fatalf("code = %q (%v)", CodeOf(err), err)
	}
}

func TestAgeTruncatedAndAltered(t *testing.T) {
	id := newKey(t)
	plain := make([]byte, 300_000)
	_, _ = rand.Read(plain)
	ct := encrypt(t, id.Recipient(), plain)

	for _, tc := range []struct {
		name string
		data []byte
	}{
		{"truncated in the middle", ct[:len(ct)/2]},
		{"missing the last chunk", ct[:len(ct)-100]},
		{"one byte flipped late", func() []byte { c := bytes.Clone(ct); c[len(c)-200] ^= 1; return c }()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, err := DecryptFrom(bytes.NewReader(tc.data), id)
			if err == nil {
				_, err = io.Copy(io.Discard, r)
			}
			if CodeOf(err) != contracts.BackupErrCorrupt {
				t.Fatalf("code = %q (%v)", CodeOf(err), err)
			}
		})
	}
	// A header cut short is corrupt too, not a wrong key.
	if _, err := DecryptFrom(bytes.NewReader(ct[:20]), id); CodeOf(err) != contracts.BackupErrCorrupt {
		t.Fatalf("short header: code = %q", CodeOf(err))
	}
}

func TestParseRecipientAndIdentity(t *testing.T) {
	id := newKey(t)
	good := id.Recipient().String()
	if _, err := ParseRecipient(good); err != nil {
		t.Fatal(err)
	}
	// Swap the last character for a different one (a random key can end in "q").
	last := "q"
	if strings.HasSuffix(good, "q") {
		last = "p"
	}
	bad := []string{"", "age1", "age1notvalid", good + "x", strings.ToUpper(good),
		good[:len(good)-1] + last, // checksum broken
		id.String(),               // a private key is not a recipient
		"ssh-ed25519 AAAA",
	}
	for _, s := range bad {
		_, err := ParseRecipient(s)
		if CodeOf(err) != contracts.BackupErrRecipientInvalid {
			t.Errorf("recipient %q: code %q", s, CodeOf(err))
		}
		if err != nil && strings.Contains(err.Error(), "age1") {
			t.Errorf("the error echoes the input: %v", err)
		}
	}
	if _, err := ParseIdentity(id.String()); err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{"", good, "AGE-SECRET-KEY-1", id.String() + "z"} {
		_, err := ParseIdentity(s)
		if CodeOf(err) != contracts.BackupErrKeyInvalid {
			t.Errorf("identity %q: code %q", s, CodeOf(err))
		}
		if err != nil && strings.Contains(err.Error(), "AGE-SECRET") {
			t.Errorf("the error echoes the key: %v", err)
		}
	}
}

func TestFingerprint(t *testing.T) {
	// The same constant is asserted in the panel's tests (backups-unit.test.ts):
	// both sides must compute the same fingerprint for the same recipient.
	f := Fingerprint("age1abc")
	if f != "87a7f3079f95" {
		t.Fatalf("fingerprint of age1abc = %q", f)
	}
	if len(f) != 12 || strings.Trim(f, "0123456789abcdef") != "" {
		t.Fatalf("fingerprint %q", f)
	}
	if Fingerprint("age1abc") != f || Fingerprint("age1abd") == f {
		t.Fatal("fingerprint is not a stable function of the recipient")
	}
}

func TestCodeOf(t *testing.T) {
	if CodeOf(nil) != "" || CodeOf(errors.New("x")) != contracts.BackupErrInternal {
		t.Fatal("nil and unknown errors")
	}
	if CodeOf(fail(contracts.BackupErrBusy)) != contracts.BackupErrBusy {
		t.Fatal("own code")
	}
	if CodeOf(errors.Join(errors.New("x"), fail(contracts.BackupErrCorrupt))) != contracts.BackupErrCorrupt {
		t.Fatal("wrapped code")
	}
}
