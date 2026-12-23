package dbaccess

import (
	"context"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

// The per-database files the gateway reads (the desktop contract). They live in
// the grants volume at <dir>/<gateway_label>/ and are replaced atomically
// (temp file in the same directory, fsync, rename). The agent writes them; the
// gateway mounts the subpath read-only. They never contain a verifier, a
// password or a token: a Grant has no field that could hold one.

const (
	grantsFile = "grants.json"
	certsFile  = "certs.json"
)

var gatewayDirRe = regexp.MustCompile(`^dbg-[0-9a-f]{10}$`)

// Grant is one open window as the gateway sees it.
type Grant struct {
	WindowID  string    `json:"window_id"`
	Email     string    `json:"email"`
	ExpiresAt time.Time `json:"expires_at"`
	Access    string    `json:"access"`
}

// grantsDoc is the exact grants.json shape.
type grantsDoc struct {
	Windows []grantJSON `json:"windows"`
}

type grantJSON struct {
	WindowID  string `json:"window_id"`
	Email     string `json:"email"`
	ExpiresAt string `json:"expires_at"`
	Access    string `json:"access"`
}

// NormEmail trims and lower-cases an email for the grants file, and refuses any
// address that is not plain ASCII, BEFORE lower-casing: Go lower-cases some
// letters (U+0130, the dotted capital I) to a plain ASCII letter, which would
// make "victim@gma\u0130l.com" match the window of "victim@gmail.com", a
// different domain. The gateway applies the same rule to the Access JWT's email.
func NormEmail(e string) (string, bool) {
	e = strings.TrimSpace(e)
	if e == "" {
		return "", false
	}
	for i := 0; i < len(e); i++ {
		if c := e[i]; c <= 0x20 || c >= 0x7f {
			return "", false
		}
	}
	return strings.ToLower(e), true
}

// RenderGrants renders grants.json. The email goes through NormEmail (the
// gateway compares it with the Access JWT's email, treated the same way) and
// the expiry is RFC 3339 in UTC, rounded down to the second.
func RenderGrants(grants []Grant) ([]byte, error) {
	doc := grantsDoc{Windows: make([]grantJSON, 0, len(grants))}
	for _, g := range grants {
		if g.Access != "read" && g.Access != "write" {
			return nil, fmt.Errorf("bad access level %q", g.Access)
		}
		email, ok := NormEmail(g.Email)
		if !ok {
			return nil, errors.New("an email address that is not plain ASCII cannot be put in the grants file")
		}
		doc.Windows = append(doc.Windows, grantJSON{
			WindowID:  g.WindowID,
			Email:     email,
			ExpiresAt: g.ExpiresAt.UTC().Truncate(time.Second).Format(time.RFC3339),
			Access:    g.Access,
		})
	}
	return json.Marshal(doc)
}

// sharedCerts returns the one CertFetcher of this process for a team and master
// file. Every job handler and the reaper use it, so they all see the same last
// fetch and none of them overwrites fresh certs with an older copy.
func sharedCerts(team, master string) *CertFetcher {
	certsMu.Lock()
	defer certsMu.Unlock()
	key := team + "\x00" + master
	if c, ok := certsByKey[key]; ok {
		return c
	}
	c := &CertFetcher{Team: team, Master: master}
	certsByKey[key] = c
	return c
}

var (
	certsMu    sync.Mutex
	certsByKey = map[string]*CertFetcher{}
)

// Files writes the per-database grants and certs files under Dir.
type Files struct {
	Dir string
}

func (f Files) dbDir(label string) (string, error) {
	if !gatewayDirRe.MatchString(label) {
		return "", fmt.Errorf("bad gateway label %q", label)
	}
	return filepath.Join(f.Dir, label), nil
}

// WriteGrants replaces grants.json (creating the database's directory, 0755).
// It rewrites nothing when the content is already right.
func (f Files) WriteGrants(label string, grants []Grant) error {
	body, err := RenderGrants(grants)
	if err != nil {
		return err
	}
	dir, err := f.dbDir(label)
	if err != nil {
		return err
	}
	return writeAtomic(dir, grantsFile, body)
}

// WriteCerts copies the validated certs body into the database's directory.
func (f Files) WriteCerts(label string, body []byte) error {
	dir, err := f.dbDir(label)
	if err != nil {
		return err
	}
	return writeAtomic(dir, certsFile, body)
}

// ReadGrants returns what grants.json holds (for reconcile and tests).
func (f Files) ReadGrants(label string) ([]byte, error) {
	dir, err := f.dbDir(label)
	if err != nil {
		return nil, err
	}
	return os.ReadFile(filepath.Join(dir, grantsFile))
}

// Delete removes the database's directory and both files.
func (f Files) Delete(label string) error {
	dir, err := f.dbDir(label)
	if err != nil {
		return err
	}
	if err := os.RemoveAll(dir); err != nil {
		return fmt.Errorf("remove gateway files: %w", err)
	}
	return nil
}

// Exists reports whether the database's directory exists.
func (f Files) Exists(label string) bool {
	dir, err := f.dbDir(label)
	if err != nil {
		return false
	}
	_, err = os.Stat(dir)
	return err == nil
}

// Labels lists the gateway directories on disk (for the leftover sweep).
func (f Files) Labels() ([]string, error) {
	entries, err := os.ReadDir(f.Dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("list gateway files: %w", err)
	}
	var out []string
	for _, e := range entries {
		if e.IsDir() && gatewayDirRe.MatchString(e.Name()) {
			out = append(out, e.Name())
		}
	}
	return out, nil
}

func writeAtomic(dir, name string, body []byte) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("create gateway directory: %w", err)
	}
	if err := os.Chmod(dir, 0o755); err != nil {
		return fmt.Errorf("chmod gateway directory: %w", err)
	}
	final := filepath.Join(dir, name)
	if old, err := os.ReadFile(final); err == nil && string(old) == string(body) {
		return nil
	}
	tmp, err := os.CreateTemp(dir, "."+name+".*.tmp")
	if err != nil {
		return fmt.Errorf("write %s: %w", name, err)
	}
	cleanup := func() { _ = os.Remove(tmp.Name()) }
	if _, err := tmp.Write(body); err != nil {
		_ = tmp.Close()
		cleanup()
		return fmt.Errorf("write %s: %w", name, err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		cleanup()
		return fmt.Errorf("sync %s: %w", name, err)
	}
	if err := tmp.Close(); err != nil {
		cleanup()
		return fmt.Errorf("close %s: %w", name, err)
	}
	if err := os.Chmod(tmp.Name(), 0o644); err != nil { // readable by uid 65534
		cleanup()
		return fmt.Errorf("chmod %s: %w", name, err)
	}
	if err := os.Rename(tmp.Name(), final); err != nil {
		cleanup()
		return fmt.Errorf("replace %s: %w", name, err)
	}
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
	return nil
}

// ---- certs

const (
	certsPath       = "/cdn-cgi/access/certs"
	certsMaxBytes   = 256 << 10
	certsTimeout    = 10 * time.Second
	certsMinModulus = 2048
)

// CertFetcher fetches the Access team's signing certificates from the ONE
// configured team domain, over HTTPS only, and keeps the last good body.
// A response replaces it only after it is validated; any failure keeps the
// previous body, so a bad or hostile response never reaches a gateway.
type CertFetcher struct {
	// Team is ACCESS_TEAM_DOMAIN (a host name, from the validated config).
	Team string
	// Client is the HTTP client. Nil builds one with a timeout and no redirects.
	Client *http.Client
	// Master is the path of the last good body on disk ("" keeps it in memory only).
	Master string

	mu      sync.Mutex
	last    []byte
	fetched time.Time
}

func (c *CertFetcher) client() *http.Client {
	if c.Client != nil {
		return c.Client
	}
	return &http.Client{
		Timeout: certsTimeout,
		// A redirect could send the request to another host: refuse every one.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// url is always https and always the configured team host.
func (c *CertFetcher) url() (string, error) {
	if c.Team == "" || strings.ContainsAny(c.Team, "/@?#\\ ") {
		return "", errors.New("the Access team domain is not set")
	}
	u := url.URL{Scheme: "https", Host: c.Team, Path: certsPath}
	return u.String(), nil
}

// Refresh fetches, validates and stores the certs. It returns the body to use:
// the new one on success, otherwise the last good one with the error.
func (c *CertFetcher) Refresh(ctx context.Context) ([]byte, error) {
	body, err := c.fetch(ctx)
	c.mu.Lock()
	defer c.mu.Unlock()
	if err != nil {
		return c.lastLocked(), err
	}
	c.last, c.fetched = body, time.Now()
	if c.Master != "" {
		if werr := writeAtomic(filepath.Dir(c.Master), filepath.Base(c.Master), body); werr != nil {
			return body, werr
		}
	}
	return body, nil
}

// Current returns the last good body (from memory, else from the master file).
func (c *CertFetcher) Current() []byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.lastLocked()
}

func (c *CertFetcher) lastLocked() []byte {
	if c.last == nil && c.Master != "" {
		if b, err := os.ReadFile(c.Master); err == nil && ValidateCerts(b) == nil {
			c.last = b
		}
	}
	return c.last
}

// Age is the time since the last successful fetch (a huge value when none).
func (c *CertFetcher) Age() time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.fetched.IsZero() {
		return 1 << 62
	}
	return time.Since(c.fetched)
}

func (c *CertFetcher) fetch(ctx context.Context) ([]byte, error) {
	u, err := c.url()
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, certsTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, errors.New("could not build the certs request")
	}
	req.Header.Set("Accept", "application/json")
	resp, err := c.client().Do(req)
	if err != nil {
		return nil, errors.New("could not fetch the Access certs") // the error text could carry the URL
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("the Access certs request returned status %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, certsMaxBytes+1))
	if err != nil {
		return nil, errors.New("could not read the Access certs")
	}
	if len(body) > certsMaxBytes {
		return nil, errors.New("the Access certs response is too large")
	}
	if err := ValidateCerts(body); err != nil {
		return nil, err
	}
	return body, nil
}

// ValidateCerts checks a certs body before it can replace the last good one: JSON
// with a non-empty keys list in which every key is an RSA key with an id and a
// modulus of at least 2048 bits that parses.
func ValidateCerts(b []byte) error {
	var doc struct {
		Keys []struct {
			Kid string `json:"kid"`
			Kty string `json:"kty"`
			N   string `json:"n"`
			E   string `json:"e"`
		} `json:"keys"`
	}
	if len(b) == 0 || len(b) > certsMaxBytes {
		return errors.New("the Access certs body has a bad size")
	}
	if err := json.Unmarshal(b, &doc); err != nil {
		return errors.New("the Access certs are not valid JSON")
	}
	if len(doc.Keys) == 0 {
		return errors.New("the Access certs list no keys")
	}
	for _, k := range doc.Keys {
		if k.Kid == "" || k.Kty != "RSA" {
			return errors.New("the Access certs hold a key that is not an RSA key with an id")
		}
		n, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(k.N, "="))
		if err != nil {
			return errors.New("the Access certs hold an unreadable key")
		}
		e, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(k.E, "="))
		if err != nil || len(e) == 0 || len(e) > 8 {
			return errors.New("the Access certs hold an unreadable key")
		}
		pub := rsa.PublicKey{N: new(big.Int).SetBytes(n), E: int(new(big.Int).SetBytes(e).Int64())}
		if pub.N.BitLen() < certsMinModulus || pub.E < 3 {
			return errors.New("the Access certs hold a weak key")
		}
	}
	return nil
}
