package gateway

import (
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

// Denied is a refusal with a fixed, loggable reason code (never token text).
type Denied string

func (d Denied) Error() string { return "denied: " + string(d) }

// FrontDoor proves who is connecting. AccessJWT is the implementation; a
// signed-ticket one could replace it if Cloudflare Access is ever rejected.
type FrontDoor interface {
	// Identify returns the lower-cased, trimmed email of the caller, or a
	// Denied error. It must never trust a plain header.
	Identify(r *http.Request, now time.Time) (email string, err error)
	// Refresh re-reads whatever key material it uses. A failure keeps the last
	// good material.
	Refresh() error
}

const (
	accessHeader = "Cf-Access-Jwt-Assertion"
	maxTokenLen  = 8192
)

var errUnknownKid = errors.New("unknown kid")

// AccessJWT checks the Cloudflare Access token: RS256 only, signature against
// the team's keys, exp (required), iss and aud. The team has another Access
// application with the same issuer, so aud is essential.
type AccessJWT struct {
	issuer, aud, certsPath string
	keys                   atomic.Pointer[map[string]*rsa.PublicKey]
}

// NewAccessJWT builds the front door. It does not fail on a missing or bad
// certs file: with no keys it refuses everything until a good file appears.
func NewAccessJWT(issuer, aud, certsPath string) *AccessJWT {
	a := &AccessJWT{issuer: strings.TrimRight(issuer, "/"), aud: aud, certsPath: certsPath}
	_ = a.Refresh()
	return a
}

// Refresh reloads certs.json. On any problem the previous keys stay.
func (a *AccessJWT) Refresh() error {
	b, err := readLimited(a.certsPath)
	if err != nil {
		return fmt.Errorf("read certs: %w", err)
	}
	m, err := parseCerts(b)
	if err != nil {
		return err
	}
	a.keys.Store(&m)
	return nil
}

// KeyCount is the number of usable keys held.
func (a *AccessJWT) KeyCount() int {
	if p := a.keys.Load(); p != nil {
		return len(*p)
	}
	return 0
}

func parseCerts(b []byte) (map[string]*rsa.PublicKey, error) {
	var doc struct {
		Keys []struct {
			Kid string `json:"kid"`
			Kty string `json:"kty"`
			N   string `json:"n"`
			E   string `json:"e"`
		} `json:"keys"`
		PublicCerts []struct {
			Kid  string `json:"kid"`
			Cert string `json:"cert"`
		} `json:"public_certs"`
	}
	if err := json.Unmarshal(b, &doc); err != nil {
		return nil, fmt.Errorf("parse certs: %w", err)
	}
	okKey := func(k *rsa.PublicKey) bool { return k.N.BitLen() >= 2048 && k.E >= 3 && k.E%2 == 1 }
	m := map[string]*rsa.PublicKey{}
	for _, k := range doc.Keys {
		if k.Kty != "RSA" || k.Kid == "" {
			continue
		}
		nb, err1 := base64.RawURLEncoding.DecodeString(k.N)
		eb, err2 := base64.RawURLEncoding.DecodeString(k.E)
		if err1 != nil || err2 != nil || len(eb) == 0 || len(eb) > 3 {
			continue
		}
		e := 0
		for _, c := range eb {
			e = e<<8 | int(c)
		}
		pk := &rsa.PublicKey{N: new(big.Int).SetBytes(nb), E: e}
		if okKey(pk) {
			m[k.Kid] = pk
		}
	}
	for _, c := range doc.PublicCerts {
		blk, _ := pem.Decode([]byte(c.Cert))
		if blk == nil || c.Kid == "" {
			continue
		}
		crt, err := x509.ParseCertificate(blk.Bytes)
		if err != nil {
			continue
		}
		if pk, isRSA := crt.PublicKey.(*rsa.PublicKey); isRSA && okKey(pk) {
			if _, dup := m[c.Kid]; !dup {
				m[c.Kid] = pk
			}
		}
	}
	if len(m) == 0 {
		return nil, errors.New("no usable RSA keys in certs")
	}
	return m, nil
}

type accessClaims struct {
	Email string `json:"email"`
	jwt.RegisteredClaims
}

// Identify implements FrontDoor.
func (a *AccessJWT) Identify(r *http.Request, now time.Time) (string, error) {
	raw := r.Header.Get(accessHeader)
	if raw == "" {
		return "", Denied("no_token")
	}
	if len(raw) > maxTokenLen {
		return "", Denied("malformed")
	}
	kp := a.keys.Load()
	if kp == nil || len(*kp) == 0 {
		return "", Denied("no_keys")
	}
	keys := *kp
	parser := jwt.NewParser(
		jwt.WithValidMethods([]string{"RS256"}),
		jwt.WithIssuer(a.issuer),
		jwt.WithAudience(a.aud),
		jwt.WithExpirationRequired(),
		jwt.WithLeeway(10*time.Second),
		jwt.WithTimeFunc(func() time.Time { return now }),
	)
	var c accessClaims
	_, err := parser.ParseWithClaims(raw, &c, func(t *jwt.Token) (any, error) {
		kid, _ := t.Header["kid"].(string)
		if k, ok := keys[kid]; ok {
			return k, nil
		}
		return nil, errUnknownKid
	})
	if err != nil {
		switch {
		case errors.Is(err, errUnknownKid):
			return "", Denied("unknown_kid")
		case errors.Is(err, jwt.ErrTokenExpired):
			return "", Denied("expired")
		case errors.Is(err, jwt.ErrTokenInvalidAudience):
			return "", Denied("aud_mismatch")
		case errors.Is(err, jwt.ErrTokenInvalidIssuer):
			return "", Denied("iss_mismatch")
		case errors.Is(err, jwt.ErrTokenSignatureInvalid):
			return "", Denied("bad_signature")
		case errors.Is(err, jwt.ErrTokenMalformed):
			return "", Denied("malformed")
		default:
			return "", Denied("invalid")
		}
	}
	email := normEmail(c.Email)
	if email == "" {
		return "", Denied("no_email")
	}
	return email, nil
}
