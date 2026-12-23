package cloudflare

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
)

const tunnelConfigRoute = "/accounts/%s/cfd_tunnel/%s/configurations"

// The tunnel configuration is replaced whole by a PUT, so nothing Cloudflare
// returned may be dropped. Both types therefore decode into a map first: the
// keys Modulo knows go into their fields, every other key lands in Extra and is
// written back unchanged. (GET is not documented, so shapes are tolerant.)

var ingressKnown = map[string]bool{"hostname": true, "path": true, "service": true, "originRequest": true}
var configKnown = map[string]bool{"ingress": true, "originRequest": true, "warp-routing": true}

// UnmarshalJSON keeps every key of the rule.
func (r *IngressRule) UnmarshalJSON(b []byte) error {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(b, &m); err != nil {
		return err
	}
	*r = IngressRule{}
	for _, k := range []string{"hostname", "path", "service"} {
		raw, ok := m[k]
		if !ok || string(raw) == "null" {
			continue
		}
		var s string
		if err := json.Unmarshal(raw, &s); err != nil {
			return fmt.Errorf("ingress rule %q is not a string", k)
		}
		switch k {
		case "hostname":
			r.Hostname = s
		case "path":
			r.Path = s
		case "service":
			r.Service = s
		}
	}
	if raw, ok := m["originRequest"]; ok && string(raw) != "null" {
		r.OriginRequest = raw
	}
	for k, v := range m {
		if !ingressKnown[k] {
			if r.Extra == nil {
				r.Extra = map[string]json.RawMessage{}
			}
			r.Extra[k] = v
		}
	}
	return nil
}

// MarshalJSON writes the rule with every unknown key.
func (r IngressRule) MarshalJSON() ([]byte, error) {
	m := make(map[string]json.RawMessage, len(r.Extra)+4)
	for k, v := range r.Extra {
		m[k] = v
	}
	if r.Hostname != "" {
		m["hostname"], _ = json.Marshal(r.Hostname)
	}
	if r.Path != "" {
		m["path"], _ = json.Marshal(r.Path)
	}
	m["service"], _ = json.Marshal(r.Service)
	if len(r.OriginRequest) > 0 {
		m["originRequest"] = r.OriginRequest
	}
	return json.Marshal(m)
}

// UnmarshalJSON keeps every key of the config object.
func (c *TunnelConfig) UnmarshalJSON(b []byte) error {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(b, &m); err != nil {
		return err
	}
	v := c.Version
	*c = TunnelConfig{Version: v}
	if raw, ok := m["ingress"]; ok && string(raw) != "null" {
		if err := json.Unmarshal(raw, &c.Ingress); err != nil {
			return fmt.Errorf("ingress: %w", err)
		}
	}
	if raw, ok := m["originRequest"]; ok && string(raw) != "null" {
		c.OriginRequest = raw
	}
	if raw, ok := m["warp-routing"]; ok && string(raw) != "null" {
		c.WarpRouting = raw
	}
	for k, raw := range m {
		if !configKnown[k] {
			if c.Extra == nil {
				c.Extra = map[string]json.RawMessage{}
			}
			c.Extra[k] = raw
		}
	}
	return nil
}

// MarshalJSON writes the config with every unknown key.
func (c TunnelConfig) MarshalJSON() ([]byte, error) {
	m := make(map[string]json.RawMessage, len(c.Extra)+3)
	for k, v := range c.Extra {
		m[k] = v
	}
	ing := c.Ingress
	if ing == nil {
		ing = []IngressRule{}
	}
	m["ingress"], _ = json.Marshal(ing)
	if len(c.OriginRequest) > 0 {
		m["originRequest"] = c.OriginRequest
	}
	if len(c.WarpRouting) > 0 {
		m["warp-routing"] = c.WarpRouting
	}
	return json.Marshal(m)
}

// GetTunnelConfig reads the tunnel's remote configuration.
func (c *Client) GetTunnelConfig(ctx context.Context, accountID, tunnelID string) (TunnelConfig, error) {
	env, err := c.call(ctx, http.MethodGet, tunnelConfigRoute, []string{accountID, tunnelID}, nil, nil)
	if err != nil {
		return TunnelConfig{}, err
	}
	var res struct {
		Config  *TunnelConfig   `json:"config"`
		Version json.RawMessage `json:"version"`
	}
	if err := decodeResult(http.MethodGet, tunnelConfigRoute, env, &res); err != nil {
		return TunnelConfig{}, err
	}
	var cfg TunnelConfig
	if res.Config != nil {
		cfg = *res.Config
	}
	// version may be a number or a string; unknown is 0.
	var n int
	if json.Unmarshal(res.Version, &n) == nil {
		cfg.Version = n
	}
	return cfg, nil
}

// PutTunnelConfig replaces the tunnel's remote configuration with cfg.
func (c *Client) PutTunnelConfig(ctx context.Context, accountID, tunnelID string, cfg TunnelConfig) error {
	_, err := c.call(ctx, http.MethodPut, tunnelConfigRoute, []string{accountID, tunnelID}, nil, map[string]any{"config": cfg})
	return err
}
