package github

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// DefaultBaseURL is the public GitHub API.
const DefaultBaseURL = "https://api.github.com"

// ErrForbidden is returned when GitHub answers 403: the App lacks a permission
// (for Deployments: "Deployments: Read and write" is missing or not yet
// accepted on the installation).
var ErrForbidden = errors.New("github: the App is not permitted to do this (HTTP 403)")

// ErrNotFound is returned when GitHub answers 404 for a repo the App
// can no longer reach (deleted, renamed, access removed).
var ErrNotFound = errors.New("github: repository or branch not found, or the App has no access")

// Client is the GitHub API client for the Modulo App.
type Client struct {
	AppID   int64
	Key     *rsa.PrivateKey
	BaseURL string // injectable for tests; DefaultBaseURL when empty
	HTTP    *http.Client
	Now     func() time.Time
}

// NewClient parses the App's PEM private key (PKCS#1 or PKCS#8). The key text
// is never included in an error.
func NewClient(appID int64, privateKeyPEM string) (*Client, error) {
	key, err := ParsePrivateKey(privateKeyPEM)
	if err != nil {
		return nil, err
	}
	return &Client{
		AppID: appID, Key: key, BaseURL: DefaultBaseURL,
		HTTP: &http.Client{Timeout: 30 * time.Second}, Now: time.Now,
	}, nil
}

// ParsePrivateKey reads an RSA private key from PEM.
func ParsePrivateKey(p string) (*rsa.PrivateKey, error) {
	blk, _ := pem.Decode([]byte(p))
	if blk == nil {
		return nil, errors.New("github app private key is not PEM encoded")
	}
	if k, err := x509.ParsePKCS1PrivateKey(blk.Bytes); err == nil {
		return k, nil
	}
	k, err := x509.ParsePKCS8PrivateKey(blk.Bytes)
	if err != nil {
		return nil, errors.New("github app private key is not a valid RSA key")
	}
	rk, ok := k.(*rsa.PrivateKey)
	if !ok {
		return nil, errors.New("github app private key is not an RSA key")
	}
	return rk, nil
}

// SignJWT makes the App JWT: RS256, iss = app id, iat 60 s in the past (clock
// drift), exp 9 minutes after iat (GitHub's maximum is 10).
func SignJWT(key *rsa.PrivateKey, appID int64, now time.Time) (string, error) {
	enc := base64.RawURLEncoding
	header, _ := json.Marshal(map[string]string{"alg": "RS256", "typ": "JWT"})
	claims, _ := json.Marshal(map[string]any{
		"iss": strconv.FormatInt(appID, 10),
		"iat": now.Add(-60 * time.Second).Unix(),
		"exp": now.Add(8 * time.Minute).Unix(), // exp - iat = 9 min, under the 10 min maximum
	})
	signing := enc.EncodeToString(header) + "." + enc.EncodeToString(claims)
	sum := sha256.Sum256([]byte(signing))
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, sum[:])
	if err != nil {
		return "", fmt.Errorf("sign app jwt: %w", err)
	}
	return signing + "." + enc.EncodeToString(sig), nil
}

// TokenRequest is the body sent to /app/installations/{id}/access_tokens.
type TokenRequest struct {
	Repositories []string          `json:"repositories"`
	Permissions  map[string]string `json:"permissions"`
}

// NewTokenRequest scopes a token to one repo (by name, without the owner)
// with contents:read and statuses:write only.
func NewTokenRequest(repoName string) TokenRequest {
	return TokenRequest{
		Repositories: []string{repoName},
		Permissions:  map[string]string{"contents": "read", "statuses": "write"},
	}
}

// NewDeploymentsTokenRequest is NewTokenRequest plus deployments:write, for the
// notifier. It is a separate request so a missing Deployments permission on
// the App can never break the build's own token (clone and statuses).
func NewDeploymentsTokenRequest(repoName string) TokenRequest {
	r := NewTokenRequest(repoName)
	r.Permissions["deployments"] = "write"
	return r
}

func (c *Client) base() string {
	if c.BaseURL == "" {
		return DefaultBaseURL
	}
	return strings.TrimRight(c.BaseURL, "/")
}

func (c *Client) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

func (c *Client) httpc() *http.Client {
	if c.HTTP != nil {
		return c.HTTP
	}
	return &http.Client{Timeout: 30 * time.Second}
}

// do sends a request with a bearer credential and decodes a JSON reply. The
// credential never appears in an error.
func (c *Client) do(ctx context.Context, method, path, bearer string, body, out any) error {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return fmt.Errorf("encode request: %w", err)
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base()+path, rd)
	if err != nil {
		return fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+bearer)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", "modulo-agent")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.httpc().Do(req)
	if err != nil {
		// net/http errors carry the URL, not headers; still, drop the wrapped
		// chain's details we do not need.
		var ue *url.Error
		if errors.As(err, &ue) {
			return fmt.Errorf("github %s %s: %w", method, path, ue.Err)
		}
		return fmt.Errorf("github %s %s: %w", method, path, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode == http.StatusNotFound {
		return fmt.Errorf("github %s %s: %w (HTTP %d)", method, path, ErrNotFound, resp.StatusCode)
	}
	if resp.StatusCode == http.StatusForbidden {
		return fmt.Errorf("github %s %s: %w", method, path, ErrForbidden)
	}
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("github %s %s: HTTP %d", method, path, resp.StatusCode)
	}
	if out != nil {
		if err := json.Unmarshal(raw, out); err != nil {
			return fmt.Errorf("github %s %s: bad reply: %w", method, path, err)
		}
	}
	return nil
}

// InstallationToken mints a token scoped to one repo.
func (c *Client) InstallationToken(ctx context.Context, installationID int64, repoName string) (Token, error) {
	return c.mint(ctx, installationID, NewTokenRequest(repoName))
}

// InstallationTokenWithDeployments mints a token like InstallationToken that
// can also create GitHub Deployments. It fails (HTTP 422 or 403) when the App
// does not have the Deployments permission yet; callers fall back to
// InstallationToken.
func (c *Client) InstallationTokenWithDeployments(ctx context.Context, installationID int64, repoName string) (Token, error) {
	return c.mint(ctx, installationID, NewDeploymentsTokenRequest(repoName))
}

func (c *Client) mint(ctx context.Context, installationID int64, req TokenRequest) (Token, error) {
	jwt, err := SignJWT(c.Key, c.AppID, c.now())
	if err != nil {
		return Token{}, err
	}
	var out struct {
		Token string `json:"token"`
	}
	path := "/app/installations/" + strconv.FormatInt(installationID, 10) + "/access_tokens"
	if err := c.do(ctx, http.MethodPost, path, jwt, req, &out); err != nil {
		return Token{}, err
	}
	if out.Token == "" {
		return Token{}, errors.New("github returned an empty installation token")
	}
	return NewToken(out.Token), nil
}

// HeadCommit resolves a ref (a branch name or a sha) to its commit.
func (c *Client) HeadCommit(ctx context.Context, tok Token, fullName, ref string) (Commit, error) {
	var out struct {
		SHA    string `json:"sha"`
		Commit struct {
			Message string `json:"message"`
		} `json:"commit"`
	}
	path := "/repos/" + fullName + "/commits/" + url.PathEscape(ref)
	if err := c.do(ctx, http.MethodGet, path, tok.Value(), nil, &out); err != nil {
		return Commit{}, err
	}
	if len(out.SHA) != 40 {
		return Commit{}, errors.New("github returned a bad commit sha")
	}
	return Commit{SHA: out.SHA, Message: out.Commit.Message}, nil
}

// CreateStatus sets a commit status.
func (c *Client) CreateStatus(ctx context.Context, tok Token, fullName, sha string, st Status) error {
	body := map[string]string{
		"state": st.State, "context": st.Context,
		"target_url": st.TargetURL, "description": st.Description,
	}
	return c.do(ctx, http.MethodPost, "/repos/"+fullName+"/statuses/"+sha, tok.Value(), body, nil)
}
