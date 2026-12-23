// Package hostname validates custom-domain hostnames. The same rules
// are in panel/src/shared/hostname.ts, and both run the vectors in
// contracts/testdata/hostnames.json so they cannot drift. The database CHECK on
// domains.hostname (migration 00004) is the last line; this gives readable reasons.
package hostname

import (
	"errors"
	"regexp"
	"strings"

	"github.com/ashis05/modulo/contracts"
)

// Reason says why a hostname was refused. "" means it is fine.
type Reason string

const (
	OK                 Reason = ""
	Invalid            Reason = "invalid"
	BaseDomain         Reason = "base_domain"
	WildcardNotAllowed Reason = "wildcard_not_allowed"
	TooLong            Reason = "too_long"
)

// ErrInvalid is returned by Normalize for anything that is not a bare hostname.
var ErrInvalid = errors.New("not a hostname")

// MaxLength is the longest hostname DNS allows.
const MaxLength = 253

var (
	// Same as the CHECK in migration 00004: lowercase labels of 1 to 63
	// characters, at least two labels, an optional single leading "*.".
	syntaxRe  = regexp.MustCompile(`^(\*\.)?([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
	numericRe = regexp.MustCompile(`^[0-9.]+$`)
)

// Normalize turns what a user typed into a candidate hostname: trims spaces,
// lowercases, strips one trailing dot. It refuses a URL, a port, a path, an IP,
// inner whitespace, non-ASCII and an empty value. It does not check the name's
// shape beyond that; call Validate.
func Normalize(input string) (string, error) {
	s := strings.TrimSpace(input)
	if s == "" {
		return "", ErrInvalid
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c > 127 || c <= ' ' || c == 127 || strings.IndexByte("/\\?#@:[]", c) >= 0 {
			return "", ErrInvalid
		}
	}
	s = strings.ToLower(s)
	s = strings.TrimSuffix(s, ".")
	if s == "" || strings.HasSuffix(s, ".") || numericRe.MatchString(s) {
		return "", ErrInvalid
	}
	return s, nil
}

// Validate checks a normalized hostname for mode ("saas" or "account") against
// the platform's base domain (APP_DOMAIN). Nothing equal to or under the base
// domain is ever a custom domain.
func Validate(h string, mode contracts.DomainMode, baseDomain string) Reason {
	if mode != contracts.DomainModeSaas && mode != contracts.DomainModeAccount {
		return Invalid
	}
	if len(h) > MaxLength {
		return TooLong
	}
	if !syntaxRe.MatchString(h) || numericRe.MatchString(h) {
		return Invalid
	}
	bare := strings.TrimPrefix(h, "*.")
	base := strings.ToLower(strings.TrimSuffix(baseDomain, "."))
	if base != "" && (bare == base || strings.HasSuffix(bare, "."+base)) {
		return BaseDomain
	}
	if bare != h && mode == contracts.DomainModeSaas {
		return WildcardNotAllowed
	}
	return OK
}

// IsWildcard reports whether h starts with "*.".
func IsWildcard(h string) bool { return strings.HasPrefix(h, "*.") }

// IsApex is a heuristic: a name with two labels is a root (apex) domain, three
// or more is a subdomain. A public suffix such as co.uk is not looked up, so
// example.co.uk is judged a subdomain and may be misjudged; the UI says so.
func IsApex(h string) bool {
	return !IsWildcard(h) && strings.Count(h, ".") == 1
}
