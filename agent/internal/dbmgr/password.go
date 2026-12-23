package dbmgr

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"

	"github.com/ashis05/modulo/agent/internal/secrets"
)

// NewPassword returns 24 random bytes as 48 hex characters. Hex is URL-safe and
// needs no quoting in SQL or in a Redis URL.
func NewPassword() (secrets.Secret, error) {
	b := make([]byte, 24)
	if _, err := rand.Read(b); err != nil {
		return secrets.Secret{}, fmt.Errorf("read random bytes: %w", err)
	}
	return secrets.NewSecret(hex.EncodeToString(b)), nil
}

// sha256Hex is the form Redis ACL files take after '#'.
func sha256Hex(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}
