package secrets

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"golang.org/x/crypto/curve25519"
	"golang.org/x/crypto/nacl/box"
)

// keyFile is the private key's name inside the keys volume.
const keyFile = "box.key"

// Keypair is the agent's Curve25519 keypair. The private half never leaves
// this process and is never printed.
type Keypair struct {
	pub   [32]byte
	priv  [32]byte
	KeyID string
}

// Public returns the public key (safe to publish).
func (k *Keypair) Public() []byte { return append([]byte(nil), k.pub[:]...) }

// KeyIDOf is the first 8 bytes of SHA-256 of a public key, hex.
func KeyIDOf(pub []byte) string {
	sum := sha256.Sum256(pub)
	return hex.EncodeToString(sum[:8])
}

// FromPrivate builds a keypair from a 32-byte private key.
func FromPrivate(priv []byte) (*Keypair, error) {
	if len(priv) != 32 {
		return nil, fmt.Errorf("private key must be 32 bytes, got %d", len(priv))
	}
	k := &Keypair{}
	copy(k.priv[:], priv)
	pub, err := curve25519.X25519(k.priv[:], curve25519.Basepoint)
	if err != nil {
		return nil, fmt.Errorf("derive public key: %w", err)
	}
	copy(k.pub[:], pub)
	k.KeyID = KeyIDOf(k.pub[:])
	return k, nil
}

// LoadOrCreate reads dir/box.key, or generates a keypair and writes it
// (mode 0400, written to a temp file then linked into place, so a crash never
// leaves a half-written key and two agents starting at once agree on one).
func LoadOrCreate(dir string) (*Keypair, error) {
	path := filepath.Join(dir, keyFile)
	raw, err := os.ReadFile(path)
	switch {
	case err == nil:
		k, err := FromPrivate(raw)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
		return k, nil
	case !errors.Is(err, os.ErrNotExist):
		return nil, fmt.Errorf("read agent key: %w", err)
	}

	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create keys dir: %w", err)
	}
	_, priv, err := box.GenerateKey(rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("generate keypair: %w", err)
	}
	tmp, err := os.CreateTemp(dir, ".box.key.*")
	if err != nil {
		return nil, fmt.Errorf("write agent key: %w", err)
	}
	defer os.Remove(tmp.Name()) // the link below keeps the real file
	if _, err := tmp.Write(priv[:]); err != nil {
		tmp.Close()
		return nil, fmt.Errorf("write agent key: %w", err)
	}
	if err := tmp.Chmod(0o400); err != nil {
		tmp.Close()
		return nil, fmt.Errorf("write agent key: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return nil, fmt.Errorf("write agent key: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return nil, fmt.Errorf("write agent key: %w", err)
	}
	if err := os.Link(tmp.Name(), path); err != nil {
		if errors.Is(err, os.ErrExist) {
			return LoadOrCreate(dir)
		}
		return nil, fmt.Errorf("install agent key: %w", err)
	}
	return FromPrivate(priv[:])
}

// ErrOpen means a sealed value could not be opened (wrong key or damaged).
var ErrOpen = errors.New("could not open sealed value")

// Open decrypts a sealed box (libsodium crypto_box_seal).
func (k *Keypair) Open(sealed []byte) ([]byte, error) {
	out, ok := box.OpenAnonymous(nil, sealed, &k.pub, &k.priv)
	if !ok {
		return nil, ErrOpen
	}
	return out, nil
}

// Seal makes a sealed box for pub. The panel does this in production; the
// agent only needs it for tests.
func Seal(pub []byte, plaintext []byte) ([]byte, error) {
	if len(pub) != 32 {
		return nil, fmt.Errorf("public key must be 32 bytes, got %d", len(pub))
	}
	var p [32]byte
	copy(p[:], pub)
	return box.SealAnonymous(nil, plaintext, &p, rand.Reader)
}
