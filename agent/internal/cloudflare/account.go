package cloudflare

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/ashis05/modulo/agent/internal/config"
)

// Zones, DNS records and tunnels (Mode 2). Request and response shapes marked
// "unverified" could not be confirmed against the API and are
// parsed tolerantly.

func isNotFound(err error) bool { return errors.Is(err, ErrNotFound) }

// ListZones returns the zones the token can see (names and ids only).
func (c *Client) ListZones(ctx context.Context) ([]Zone, error) {
	var out []Zone
	for page := 1; page <= 100; page++ {
		q := url.Values{"per_page": {"50"}, "page": {strconv.Itoa(page)}}
		env, err := c.call(ctx, http.MethodGet, "/zones", nil, q, nil)
		if err != nil {
			return nil, err
		}
		var zs []Zone
		if err := decodeResult(http.MethodGet, "/zones", env, &zs); err != nil {
			return nil, err
		}
		out = append(out, zs...)
		if len(zs) == 0 || (env.ResultInfo.TotalPages > 0 && page >= env.ResultInfo.TotalPages) || (env.ResultInfo.TotalPages == 0 && len(zs) < 50) {
			break
		}
	}
	return out, nil
}

// FindZone tries the hostname and each parent name with GET /zones?name=,
// longest first (unverified query), and returns ErrZoneNotFound.
func (c *Client) FindZone(ctx context.Context, hostname string) (Zone, error) {
	name := strings.TrimPrefix(strings.ToLower(hostname), "*.")
	for name != "" && strings.Contains(name, ".") {
		env, err := c.call(ctx, http.MethodGet, "/zones", nil, url.Values{"name": {name}}, nil)
		if err != nil {
			return Zone{}, err
		}
		var zs []Zone
		if err := decodeResult(http.MethodGet, "/zones", env, &zs); err != nil {
			return Zone{}, err
		}
		for _, z := range zs {
			if z.Name == name {
				return z, nil
			}
		}
		_, rest, _ := strings.Cut(name, ".")
		name = rest
	}
	return Zone{}, ErrZoneNotFound
}

func (c *Client) CreateDNSRecord(ctx context.Context, zoneID string, in DNSRecordInput) (string, error) {
	body := map[string]any{"type": "CNAME", "name": in.Name, "content": in.Content, "proxied": in.Proxied, "ttl": 1}
	if in.Comment != "" {
		body["comment"] = in.Comment
	}
	env, err := c.call(ctx, http.MethodPost, "/zones/%s/dns_records", []string{zoneID}, nil, body)
	if err != nil {
		return "", err
	}
	var r struct {
		ID string `json:"id"`
	}
	if err := decodeResult(http.MethodPost, "/zones/%s/dns_records", env, &r); err != nil {
		return "", err
	}
	return r.ID, nil
}

// DeleteDNSRecord treats ErrNotFound as success (path unverified).
func (c *Client) DeleteDNSRecord(ctx context.Context, zoneID, id string) error {
	_, err := c.call(ctx, http.MethodDelete, "/zones/%s/dns_records/%s", []string{zoneID, id}, nil, nil)
	if isNotFound(err) {
		return nil
	}
	return err
}

func (c *Client) CreateTunnel(ctx context.Context, accountID, name string) (Tunnel, error) {
	env, err := c.call(ctx, http.MethodPost, "/accounts/%s/cfd_tunnel", []string{accountID}, nil,
		map[string]any{"name": name, "config_src": "cloudflare"})
	if err != nil {
		return Tunnel{}, err
	}
	var t struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	}
	if err := decodeResult(http.MethodPost, "/accounts/%s/cfd_tunnel", env, &t); err != nil {
		return Tunnel{}, err
	}
	return Tunnel{ID: t.ID, Name: t.Name}, nil
}

// RenameTunnel PATCHes the tunnel's name. Nothing else about it changes.
func (c *Client) RenameTunnel(ctx context.Context, accountID, tunnelID, name string) error {
	_, err := c.call(ctx, http.MethodPatch, "/accounts/%s/cfd_tunnel/%s", []string{accountID, tunnelID}, nil,
		map[string]any{"name": name})
	return err
}

// TunnelToken returns the connector token. The result is a JSON string.
func (c *Client) TunnelToken(ctx context.Context, accountID, tunnelID string) (config.Secret, error) {
	const route = "/accounts/%s/cfd_tunnel/%s/token"
	env, err := c.call(ctx, http.MethodGet, route, []string{accountID, tunnelID}, nil, nil)
	if err != nil {
		return config.Secret{}, err
	}
	var s string
	if err := json.Unmarshal(env.Result, &s); err != nil || s == "" {
		return config.Secret{}, errors.New("cloudflare: GET " + strings.ReplaceAll(route, "%s", "{id}") + ": unexpected result shape")
	}
	return config.NewSecret(s), nil
}

// DeleteTunnel cleans up the tunnel's connections, then deletes it. The
// connections path is unverified; a 404 there is ignored.
func (c *Client) DeleteTunnel(ctx context.Context, accountID, tunnelID string) error {
	if _, err := c.call(ctx, http.MethodDelete, "/accounts/%s/cfd_tunnel/%s/connections", []string{accountID, tunnelID}, nil, nil); err != nil && !isNotFound(err) {
		return err
	}
	_, err := c.call(ctx, http.MethodDelete, "/accounts/%s/cfd_tunnel/%s", []string{accountID, tunnelID}, nil, nil)
	if isNotFound(err) {
		return nil
	}
	return err
}

// codes Cloudflare uses for "a record with that name already exists" and
// "a tunnel with that name already exists". Matched tolerantly, with HTTP 409.
var duplicateCodes = map[int]bool{81053: true, 81057: true, 81058: true, 1013: true}

// ListDNSRecords returns the records with exactly this name.
func (c *Client) ListDNSRecords(ctx context.Context, zoneID, name string) ([]ZoneRecord, error) {
	q := url.Values{"name": {name}, "per_page": {"100"}}
	env, err := c.call(ctx, http.MethodGet, "/zones/%s/dns_records", []string{zoneID}, q, nil)
	if err != nil {
		return nil, err
	}
	var rs []struct {
		ID      string `json:"id"`
		Type    string `json:"type"`
		Name    string `json:"name"`
		Content string `json:"content"`
		Comment string `json:"comment"`
	}
	if err := decodeResult(http.MethodGet, "/zones/%s/dns_records", env, &rs); err != nil {
		return nil, err
	}
	out := make([]ZoneRecord, 0, len(rs))
	for _, r := range rs {
		if strings.EqualFold(r.Name, name) {
			out = append(out, ZoneRecord{ID: r.ID, Type: r.Type, Name: r.Name, Content: r.Content, Comment: r.Comment})
		}
	}
	return out, nil
}

// VerifyToken checks a user token, then an account-owned token.
func (c *Client) VerifyToken(ctx context.Context, accountID string) error {
	check := func(tmpl string, ids []string) error {
		env, err := c.call(ctx, http.MethodGet, tmpl, ids, nil, nil)
		if err != nil {
			return err
		}
		var r struct {
			Status string `json:"status"`
		}
		if err := decodeResult(http.MethodGet, tmpl, env, &r); err != nil {
			return err
		}
		if r.Status != "active" {
			return fmt.Errorf("cloudflare: token is %q: %w", r.Status, ErrUnauthorized)
		}
		return nil
	}
	err := check("/user/tokens/verify", nil)
	if err == nil || !(errors.Is(err, ErrUnauthorized) || isNotFound(err)) {
		return err
	}
	if err2 := check("/accounts/%s/tokens/verify", []string{accountID}); err2 != nil {
		if errors.Is(err2, ErrUnauthorized) || isNotFound(err2) {
			return ErrUnauthorized
		}
		return err2
	}
	return nil
}

// FindTunnelByName lists live tunnels with this name.
func (c *Client) FindTunnelByName(ctx context.Context, accountID, name string) (Tunnel, bool, error) {
	q := url.Values{"name": {name}, "is_deleted": {"false"}}
	env, err := c.call(ctx, http.MethodGet, "/accounts/%s/cfd_tunnel", []string{accountID}, q, nil)
	if err != nil {
		return Tunnel{}, false, err
	}
	var ts []struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	}
	if err := decodeResult(http.MethodGet, "/accounts/%s/cfd_tunnel", env, &ts); err != nil {
		return Tunnel{}, false, err
	}
	for _, t := range ts {
		if t.Name == name && t.ID != "" {
			return Tunnel{ID: t.ID, Name: t.Name}, true, nil
		}
	}
	return Tunnel{}, false, nil
}

// TunnelConnected is true when the tunnel's status is healthy or degraded.
func (c *Client) TunnelConnected(ctx context.Context, accountID, tunnelID string) (bool, error) {
	env, err := c.call(ctx, http.MethodGet, "/accounts/%s/cfd_tunnel/%s", []string{accountID, tunnelID}, nil, nil)
	if err != nil {
		return false, err
	}
	var t struct {
		Status string `json:"status"`
	}
	if err := decodeResult(http.MethodGet, "/accounts/%s/cfd_tunnel/%s", env, &t); err != nil {
		return false, err
	}
	return t.Status == "healthy" || t.Status == "degraded", nil
}
