package backup

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"

	"filippo.io/age"
	"github.com/ashis05/modulo/contracts"
)

// ParseRecipient parses an age X25519 public key (age1...). The error is a fixed
// code and never echoes the input.
func ParseRecipient(s string) (*age.X25519Recipient, error) {
	r, err := age.ParseX25519Recipient(s)
	if err != nil {
		return nil, fail(contracts.BackupErrRecipientInvalid)
	}
	return r, nil
}

// ParseIdentity parses an age private key (AGE-SECRET-KEY-1...), pasted by a
// user for one restore. The error never echoes the input.
func ParseIdentity(s string) (*age.X25519Identity, error) {
	id, err := age.ParseX25519Identity(s)
	if err != nil {
		return nil, fail(contracts.BackupErrKeyInvalid)
	}
	return id, nil
}

// Fingerprint is the first 12 hex digits of sha256(recipient). The panel shows
// it and every backup row carries it, so a changed key stands out.
func Fingerprint(recipient string) string {
	sum := sha256.Sum256([]byte(recipient))
	return hex.EncodeToString(sum[:])[:12]
}

// EncryptTo returns a writer that encrypts to rec and writes the age stream to
// w. The caller must Close it: Close writes the final chunk. Memory use is one
// 64 KiB chunk.
func EncryptTo(w io.Writer, rec age.Recipient) (io.WriteCloser, error) {
	wc, err := age.Encrypt(w, rec)
	if err != nil {
		return nil, fail(contracts.BackupErrInternal)
	}
	return wc, nil
}

// DecryptFrom returns a reader over the plaintext of an age stream. The wrong
// key is "key_mismatch"; a damaged header is "corrupt". Damage later in the
// stream (a truncated or altered chunk) shows on Read as an *Error "corrupt";
// an error from the source reader that already is an *Error keeps its code.
func DecryptFrom(r io.Reader, id age.Identity) (io.Reader, error) {
	d, err := age.Decrypt(r, id)
	if err != nil {
		var nm *age.NoIdentityMatchError
		if errors.As(err, &nm) {
			return nil, fail(contracts.BackupErrKeyMismatch)
		}
		return nil, fail(contracts.BackupErrCorrupt)
	}
	return &decryptReader{r: d}, nil
}

type decryptReader struct{ r io.Reader }

func (d *decryptReader) Read(p []byte) (int, error) {
	n, err := d.r.Read(p)
	if err != nil && err != io.EOF {
		var e *Error
		if errors.As(err, &e) {
			return n, e
		}
		return n, fail(contracts.BackupErrCorrupt)
	}
	return n, err
}
