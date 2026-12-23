package cratemgr

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"regexp"

	"github.com/ashis05/modulo/contracts"
	"github.com/google/uuid"
)

var (
	keyIDRe     = regexp.MustCompile(contracts.CrateGarageKeyIDPattern)
	keySecretRe = regexp.MustCompile(contracts.CrateGarageSecretPattern)
)

// ValidKeyID reports whether id has Garage's own key shape: "GK" and 24 hex digits.
// Garage itself accepts far looser ids, so the agent enforces this.
func ValidKeyID(id string) bool { return keyIDRe.MatchString(id) }

// ValidKeySecret reports whether s is 64 hex digits.
func ValidKeySecret(s string) bool { return keySecretRe.MatchString(s) }

// newKey makes a fresh access key id and secret. The id is never reused.
func newKey() (id, secret string, err error) {
	var b [12 + 32]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", "", errors.New("random source failed")
	}
	return "GK" + hex.EncodeToString(b[:12]), hex.EncodeToString(b[12:]), nil
}

// sameSecret compares two secrets without leaking where they differ.
func sameSecret(a, b string) bool {
	return len(a) == len(b) && subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

// Names of the keys in Garage. Every one starts with the key prefix
// (contracts.CrateKeyNamePrefix in production), so the reconcile can tell Modulo's keys
// from anything else.
func (s *Service) keyPrefix() string {
	if s.KeyPrefix != "" {
		return s.KeyPrefix
	}
	return contracts.CrateKeyNamePrefix
}
func (s *Service) browseKeyName(s3Name string) string { return s.keyPrefix() + "b-" + s3Name }
func (s *Service) linkKeyName(linkID uuid.UUID) string {
	return s.keyPrefix() + "l-" + linkID.String()
}
