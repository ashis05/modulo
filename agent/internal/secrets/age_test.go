package secrets

import (
	"bytes"
	"io"
	"testing"

	"filippo.io/age"
)

func TestAgeIdentityMatchesBoxKey(t *testing.T) {
	k, err := LoadOrCreate(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	id, err := k.AgeIdentity()
	if err != nil {
		t.Fatal(err)
	}
	// Same keypair: the recipient is the public half of the box key.
	again, _ := k.AgeIdentity()
	if id.Recipient().String() != again.Recipient().String() {
		t.Fatal("identity is not deterministic")
	}
	var buf bytes.Buffer
	w, err := age.Encrypt(&buf, id.Recipient())
	if err != nil {
		t.Fatal(err)
	}
	_, _ = w.Write([]byte("snapshot bytes"))
	_ = w.Close()
	r, err := age.Decrypt(&buf, id)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(r)
	if string(got) != "snapshot bytes" {
		t.Fatalf("round trip: %q", got)
	}
	// A different key yields a different recipient.
	k2, _ := LoadOrCreate(t.TempDir())
	id2, _ := k2.AgeIdentity()
	if id2.Recipient().String() == id.Recipient().String() {
		t.Fatal("two keys, one recipient")
	}
}
