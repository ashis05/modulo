// Package imgcheck refuses a user-built image whose config blob is huge,
// before anything pulls it or creates a container from it.
//
// A Dockerfile can double an ENV many times and copy it into LABELs; the
// container inherits them, and every Docker list, inspect and event then
// carries them into the agent's memory. The size is read from the registry
// manifest (a bounded read) and confirmed with a HEAD request for the config
// blob. The config itself is never downloaded. If the size cannot be
// determined, the image is not run: a registry that cannot be reached or that
// answers 5xx is an ordinary error (the job is retried, nothing proceeds); an
// answer that cannot be understood is a *UndeterminedError.
package imgcheck

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/ashis05/modulo/agent/internal/config"
)

const (
	// MaxConfigBytes is the largest image config blob Modulo runs. A normal
	// Railpack or Dockerfile image config is a few KB.
	MaxConfigBytes = 256 << 10
	// MaxManifestBytes bounds each manifest or index read.
	MaxManifestBytes = 1 << 20
)

const accept = "application/vnd.oci.image.manifest.v1+json, " +
	"application/vnd.oci.image.index.v1+json, " +
	"application/vnd.docker.distribution.manifest.v2+json, " +
	"application/vnd.docker.distribution.manifest.list.v2+json"

// TooLargeError means the image config is over the limit.
type TooLargeError struct{ Size int64 }

func (e *TooLargeError) Error() string {
	return fmt.Sprintf("The image's configuration is too large (%d KiB; the limit is %d KiB). "+
		"This usually means very large ENV or LABEL values in the Dockerfile.", (e.Size+1023)/1024, MaxConfigBytes>>10)
}

// UndeterminedError means the size could not be read, so the image is refused.
type UndeterminedError struct{ Why string }

func (e *UndeterminedError) Error() string {
	return "modulo could not check the size of the image's configuration, so it will not run it (" + e.Why + ")."
}

// ErrNotInRegistry means the registry has no manifest for the tag.
var ErrNotInRegistry = errors.New("the image is not in the registry")

func undetermined(format string, a ...any) error {
	return &UndeterminedError{Why: fmt.Sprintf(format, a...)}
}

// Checker reads manifests from the registry.
type Checker struct {
	// Base is the registry URL the agent reaches, e.g. http://registry:5000.
	Base     string
	User     string
	Password config.Secret
	// Hosts are the registry host names an image ref may start with (the push
	// and pull hosts). A ref for any other host is refused.
	Hosts []string
	HTTP  *http.Client
}

// ForConfig builds a Checker for the agent's registry.
func ForConfig(c config.Config) *Checker {
	var hosts []string
	for _, h := range []string{c.RegistryPushHost, c.RegistryPullHost} {
		if h != "" {
			hosts = append(hosts, h)
		}
	}
	return &Checker{Base: "http://" + c.RegistryPushHost, User: c.RegistryUser, Password: c.RegistryPassword, Hosts: hosts}
}

func (c *Checker) client() *http.Client {
	if c.HTTP != nil {
		return c.HTTP
	}
	return &http.Client{Timeout: 30 * time.Second}
}

// SplitRef splits host/repo:tag into repo and tag, for a ref on one of hosts.
func SplitRef(ref string, hosts []string) (repo, tag string, err error) {
	for _, h := range hosts {
		rest, ok := strings.CutPrefix(ref, h+"/")
		if !ok {
			continue
		}
		i := strings.LastIndexByte(rest, ':')
		if i <= 0 || i == len(rest)-1 || strings.ContainsRune(rest, '@') || strings.ContainsRune(rest[i+1:], '/') {
			return "", "", fmt.Errorf("image reference %q has no tag", ref)
		}
		return rest[:i], rest[i+1:], nil
	}
	return "", "", fmt.Errorf("image reference %q is not in Modulo's registry", ref)
}

type descriptor struct {
	MediaType   string            `json:"mediaType"`
	Digest      string            `json:"digest"`
	Size        int64             `json:"size"`
	Annotations map[string]string `json:"annotations"`
	Platform    *struct {
		OS           string `json:"os"`
		Architecture string `json:"architecture"`
	} `json:"platform"`
}

type manifest struct {
	MediaType string       `json:"mediaType"`
	Config    *descriptor  `json:"config"`
	Manifests []descriptor `json:"manifests"`
}

// MaxIndexEntries bounds an index: a normal BuildKit push has one image per
// platform plus one attestation manifest for each.
const MaxIndexEntries = 8

// Check returns the manifest digest of ref when EVERY config blob it can lead to
// is within MaxConfigBytes, so the image Docker runs (whichever entry of an index
// it picks: platform variants differ, and a custom frontend can build an index
// of a small amd64/v2 and a huge amd64) is within the limit. Attestation
// manifests are checked too. It returns a *TooLargeError for an image over the
// limit and a *UndeterminedError when a size cannot be read or the index has
// more than MaxIndexEntries entries or a nested index. It never downloads a config.
func (c *Checker) Check(ctx context.Context, ref string) (digest string, err error) {
	repo, tag, err := SplitRef(ref, c.Hosts)
	if err != nil {
		return "", undetermined("%v", err)
	}
	m, digest, err := c.fetch(ctx, repo, tag, "")
	if err != nil {
		return "", err
	}
	if len(m.Manifests) == 0 && !isIndex(m.MediaType) {
		return digest, c.checkConfig(ctx, repo, m)
	}
	if len(m.Manifests) == 0 || len(m.Manifests) > MaxIndexEntries {
		return "", undetermined("the image index has %d entries (1 to %d are accepted)", len(m.Manifests), MaxIndexEntries)
	}
	for _, d := range m.Manifests {
		if d.Digest == "" {
			return "", undetermined("an index entry has no digest")
		}
		child, _, err := c.fetch(ctx, repo, d.Digest, d.Digest)
		if err != nil {
			return "", err
		}
		if len(child.Manifests) > 0 || isIndex(child.MediaType) {
			return "", undetermined("nested image index")
		}
		if err := c.checkConfig(ctx, repo, child); err != nil {
			return "", err
		}
	}
	return digest, nil
}

// Digest returns the manifest digest ref points to now (for the check that a
// tag did not move between Check and the pull).
func (c *Checker) Digest(ctx context.Context, ref string) (string, error) {
	repo, tag, err := SplitRef(ref, c.Hosts)
	if err != nil {
		return "", undetermined("%v", err)
	}
	_, digest, err := c.fetch(ctx, repo, tag, "")
	return digest, err
}

func (c *Checker) checkConfig(ctx context.Context, repo string, m *manifest) error {
	if m.Config == nil || m.Config.Size <= 0 || m.Config.Digest == "" {
		return undetermined("the manifest has no config size")
	}
	if m.Config.Size > MaxConfigBytes {
		return &TooLargeError{Size: m.Config.Size}
	}
	// The manifest's number is the builder's claim: confirm it with HEAD.
	n, err := c.headBlob(ctx, repo, m.Config.Digest)
	if err != nil {
		return err
	}
	if n > MaxConfigBytes {
		return &TooLargeError{Size: n}
	}
	return nil
}

func isIndex(mt string) bool {
	return mt == "application/vnd.oci.image.index.v1+json" || mt == "application/vnd.docker.distribution.manifest.list.v2+json"
}

func (c *Checker) request(ctx context.Context, method, repo, kind, ref string) (*http.Response, error) {
	u := strings.TrimRight(c.Base, "/") + "/v2/" + repo + "/" + kind + "/" + url.PathEscape(ref)
	req, err := http.NewRequestWithContext(ctx, method, u, nil)
	if err != nil {
		return nil, undetermined("bad registry request")
	}
	if kind == "manifests" {
		req.Header.Set("Accept", accept)
	}
	if c.User != "" {
		req.SetBasicAuth(c.User, c.Password.Value())
	}
	resp, err := c.client().Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		// Not an *url.Error dump: it holds the URL, never the password, but keep it short.
		return nil, errors.New("registry request failed: the registry did not answer")
	}
	return resp, nil
}

// status maps a non-200 answer: 5xx is transient (an ordinary error, the job
// retries), anything else is a refusal.
func status(what string, code int) error {
	if code >= 500 {
		return fmt.Errorf("registry answered HTTP %d for the %s", code, what)
	}
	return undetermined("the registry answered HTTP %d for the %s", code, what)
}

// fetch reads one manifest with a bounded read. wantDigest, if set, is
// verified against the bytes read.
func (c *Checker) fetch(ctx context.Context, repo, ref, wantDigest string) (*manifest, string, error) {
	resp, err := c.request(ctx, http.MethodGet, repo, "manifests", ref)
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return nil, "", ErrNotInRegistry
	}
	if resp.StatusCode != http.StatusOK {
		return nil, "", status("manifest", resp.StatusCode)
	}
	if resp.ContentLength > MaxManifestBytes {
		return nil, "", undetermined("the manifest is over %d KiB", MaxManifestBytes>>10)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, MaxManifestBytes+1))
	if err != nil {
		return nil, "", errors.New("reading the manifest from the registry failed")
	}
	if len(raw) > MaxManifestBytes {
		return nil, "", undetermined("the manifest is over %d KiB", MaxManifestBytes>>10)
	}
	sum := sha256.Sum256(raw)
	digest := "sha256:" + hex.EncodeToString(sum[:])
	if wantDigest != "" {
		if digest != wantDigest {
			return nil, "", undetermined("the manifest does not match its digest")
		}
	}
	var m manifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, "", undetermined("the manifest is not valid JSON")
	}
	if m.MediaType == "" {
		m.MediaType = strings.TrimSpace(strings.SplitN(resp.Header.Get("Content-Type"), ";", 2)[0])
	}
	return &m, digest, nil
}

// headBlob returns the Content-Length of a blob without downloading it.
func (c *Checker) headBlob(ctx context.Context, repo, digest string) (int64, error) {
	resp, err := c.request(ctx, http.MethodHead, repo, "blobs", digest)
	if err != nil {
		return 0, err
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 0, status("config blob", resp.StatusCode)
	}
	if resp.ContentLength < 0 {
		return 0, undetermined("the registry gave no size for the config blob")
	}
	return resp.ContentLength, nil
}

// CheckOnly is Check without the digest, for callers that only need the verdict.
func (c *Checker) CheckOnly(ctx context.Context, ref string) error {
	_, err := c.Check(ctx, ref)
	return err
}

// IsRefusal reports whether err is one of this package's refusals.
func IsRefusal(err error) bool {
	var a *TooLargeError
	var b *UndeterminedError
	return errors.As(err, &a) || errors.As(err, &b) || errors.Is(err, ErrNotInRegistry)
}
