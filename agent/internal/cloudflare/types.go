// Package cloudflare is the agent's view of the Cloudflare API. This
// file is only the seam callers code against: the API interface and its
// plain types. The real HTTP client (client.go, hostnames.go,
// tunnelconfig.go) implements it and fake.go is the in-memory version tests use.
//
// No type here carries a secret except config.Secret, which prints as
// [redacted]. A client must never put the Authorization header or the request
// URL into an error.
//
// Field names below were checked against Cloudflare's public API reference.
package cloudflare

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/ashis05/modulo/agent/internal/config"
)

// Sentinel errors a client maps Cloudflare's responses to, so callers decide
// retry or give up without parsing messages.
var (
	// ErrNotFound: the object does not exist (a delete of it is already done).
	ErrNotFound = errors.New("cloudflare: not found")
	// ErrZoneNotFound: no zone the token can see contains the hostname.
	ErrZoneNotFound = errors.New("cloudflare: no zone for hostname")
	// ErrUnauthorized: the token is invalid, expired or lacks a permission. Permanent.
	ErrUnauthorized = errors.New("cloudflare: token rejected")
	// ErrConflict: the hostname or record already exists somewhere.
	ErrConflict = errors.New("cloudflare: already exists")
	// ErrRateLimited: back off and retry.
	ErrRateLimited = errors.New("cloudflare: rate limited")
)

// Custom hostname statuses (Cloudflare's own strings; the agent treats
// "active" as done and the "blocked", "moved", "deleted" and "*_failed" ones as failed).
const (
	HostnameActive  = "active"
	HostnamePending = "pending"
	SSLActive       = "active"
)

// CreateHostnameInput is a Mode 1 custom hostname to create. The client sends
// ssl.method "txt", ssl.type "dv" and never a wildcard.
type CreateHostnameInput struct {
	Hostname string
}

// DNSRecord is a record to show a customer, or one Modulo created: Type is
// TXT or CNAME, copied from the API response and never built by modulo.
type DNSRecord struct {
	Type  string `json:"type"`
	Name  string `json:"name"`
	Value string `json:"value"`
}

// CustomHostname is the part of a custom hostname the agent uses.
type CustomHostname struct {
	ID       string
	Hostname string
	// Status is "status" (active, pending, blocked, moved, ...).
	Status string
	// SSLStatus is "ssl.status" (pending_validation, pending_issuance, active, ...).
	SSLStatus string
	// Records are the records for the customer: the ownership TXT
	// ("ownership_verification": name, value), each "ssl.validation_records"
	// entry (txt_name/txt_value, or cname/cname_target), and the CNAME to
	// the fallback origin (added by the agent from config, not by Cloudflare).
	Records []DNSRecord
	// Errors joins "verification_errors" and "ssl.validation_errors[].message".
	Errors []string
}

// Zone is a Cloudflare zone.
type Zone struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// IngressRule is one rule of a tunnel's remote configuration. A PUT replaces
// the whole list, so every field Cloudflare returned must be sent back:
// anything not modelled here goes in Extra and is written out unchanged.
type IngressRule struct {
	Hostname      string                     `json:"hostname,omitempty"`
	Path          string                     `json:"path,omitempty"`
	Service       string                     `json:"service"`
	OriginRequest json.RawMessage            `json:"originRequest,omitempty"`
	Extra         map[string]json.RawMessage `json:"-"`
}

// TunnelConfig is "config" of GET and PUT .../cfd_tunnel/{id}/configurations.
// WarpRouting ("warp-routing"), OriginRequest and any other key must round-trip.
type TunnelConfig struct {
	Ingress       []IngressRule              `json:"ingress"`
	OriginRequest json.RawMessage            `json:"originRequest,omitempty"`
	WarpRouting   json.RawMessage            `json:"warp-routing,omitempty"`
	Extra         map[string]json.RawMessage `json:"-"`
	// Version is the configuration version Cloudflare reports (read only).
	Version int `json:"-"`
}

// Tunnel is a Cloudflare tunnel.
type Tunnel struct {
	ID   string
	Name string
}

// DNSRecordInput is a proxied CNAME Modulo creates in a user's zone (Mode 2).
type DNSRecordInput struct {
	Name    string // full name, "*.example.com"
	Content string // "<tunnel-id>.cfargotunnel.com"
	Proxied bool
	Comment string
	// Type is only read by the fake, to seed a record Modulo did not create.
	// The real client always creates a CNAME.
	Type string
}

// ZoneRecord is an existing DNS record in a zone, as ListDNSRecords returns it.
type ZoneRecord struct {
	ID      string
	Type    string
	Name    string
	Content string
	Comment string
}

// API is every Cloudflare call Modulo makes. A real client is bound to one
// token (see Factory). Every method honours ctx and wraps errors with context,
// returning the sentinels above where they apply.
type API interface {
	// Custom Hostnames (Mode 1; the platform token, zone CF_ZONE_ID).
	CreateCustomHostname(ctx context.Context, zoneID string, in CreateHostnameInput) (CustomHostname, error)
	GetCustomHostname(ctx context.Context, zoneID, id string) (CustomHostname, error)
	// DeleteCustomHostname treats ErrNotFound as success.
	DeleteCustomHostname(ctx context.Context, zoneID, id string) error
	// CountCustomHostnames is result_info.total_count of the list call (per_page 5, page 1).
	CountCustomHostnames(ctx context.Context, zoneID string) (int, error)
	// ListCustomHostnames returns every custom hostname's id and name, paging as needed (reconcile).
	ListCustomHostnames(ctx context.Context, zoneID string) ([]CustomHostname, error)

	// Tunnel configuration (remotely managed tunnels).
	GetTunnelConfig(ctx context.Context, accountID, tunnelID string) (TunnelConfig, error)
	PutTunnelConfig(ctx context.Context, accountID, tunnelID string, cfg TunnelConfig) error

	// Zones and DNS (Mode 2, the user's token).
	// FindZone returns the zone whose name is the longest suffix of hostname
	// (GET /zones?name=, trying parent names), or ErrZoneNotFound.
	FindZone(ctx context.Context, hostname string) (Zone, error)
	// ListZones returns the zones the token can see (names and ids only).
	ListZones(ctx context.Context) ([]Zone, error)
	CreateDNSRecord(ctx context.Context, zoneID string, in DNSRecordInput) (id string, err error)
	// DeleteDNSRecord treats ErrNotFound as success.
	DeleteDNSRecord(ctx context.Context, zoneID, id string) error
	// ListDNSRecords returns the records in the zone with exactly this name
	// (GET .../dns_records?name=), so a caller can refuse to touch one it did not create.
	ListDNSRecords(ctx context.Context, zoneID, name string) ([]ZoneRecord, error)

	// VerifyToken checks the token is valid and active (GET /user/tokens/verify,
	// then the account-owned variant). ErrUnauthorized when it is not.
	VerifyToken(ctx context.Context, accountID string) error
	// FindTunnelByName finds a live tunnel by its exact name.
	FindTunnelByName(ctx context.Context, accountID, name string) (Tunnel, bool, error)
	// TunnelConnected reports whether a connector is connected to the tunnel
	// (status healthy or degraded).
	TunnelConnected(ctx context.Context, accountID, tunnelID string) (bool, error)

	// Tunnels (Mode 2). CreateTunnel makes a remotely managed tunnel (config_src "cloudflare").
	CreateTunnel(ctx context.Context, accountID, name string) (Tunnel, error)
	// TunnelToken is GET .../cfd_tunnel/{id}/token. The result is a secret.
	TunnelToken(ctx context.Context, accountID, tunnelID string) (config.Secret, error)
	// RenameTunnel changes a tunnel's name (PATCH .../cfd_tunnel/{id}); the tunnel
	// keeps its id, token and connections, so traffic is not interrupted.
	// ErrUnauthorized when the token may not edit tunnels, ErrNotFound when it is gone,
	// ErrConflict when another tunnel already has the name.
	RenameTunnel(ctx context.Context, accountID, tunnelID, name string) error
	// DeleteTunnel cleans up the tunnel's connections first when it has any,
	// then deletes it. ErrNotFound is success.
	DeleteTunnel(ctx context.Context, accountID, tunnelID string) error
}

// Factory returns an API bound to one token. The platform client is
// Factory(cfg.CFAPIToken); a Mode 2 job calls it with the account's opened token.
type Factory func(token config.Secret) API
