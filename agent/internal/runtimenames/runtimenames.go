// Package runtimenames holds the Docker names the agent derives itself.
// The defaults are the modulo-* names; compose sets each one explicitly
// as well (CONNECT_NETWORK, REGISTRY_VOLUME, and so on).
//
// The values are process-wide and set once at startup (config.Load validates
// them, main.go calls Set before any job runs). A leaf package: it imports
// nothing from the agent, so dockerx, deploy, cfaccount, dbaccess, retention
// and obs/platform can all read it.
package runtimenames

import "sync/atomic"

// Names is the set of derived runtime names.
type Names struct {
	// ConnectNetwork is the compose network shared by Traefik and the Mode 2
	// connectors (CONNECT_NETWORK). Its subnet is checked, not its name alone.
	ConnectNetwork string
	// RegistryVolume is the registry's data volume (REGISTRY_VOLUME); the
	// registry garbage collector mounts it.
	RegistryVolume string
	// BuildKitVolume is the volume BuildKit keeps its cache in (BUILDKIT_VOLUME).
	BuildKitVolume string
	// GrantsVolume is the volume the gateways mount a subpath of
	// (DBGATE_GRANTS_VOLUME). Agent and gateways must move together.
	GrantsVolume string
	// ConnectorPrefix starts the Mode 2 connector container names
	// (CONNECTOR_PREFIX): <prefix><first 8 of the account id>.
	ConnectorPrefix string
	// AppPrefix starts every app container name (APP_CONTAINER_PREFIX):
	// <prefix><app slug>-<deployment short id>. The probe name is
	// <prefix>probe-<short id>.
	AppPrefix string
	// TunnelPrefix starts the name of a Cloudflare tunnel the agent creates
	// (TUNNEL_PREFIX): <prefix><project slug>.
	TunnelPrefix string
	// DatabaseNamePrefix is the family of NEW databases' container and volume
	// names (DATABASE_NAME_PREFIX): <prefix>-db-<8 hex>, <prefix>-dbdata-<8 hex>.
	DatabaseNamePrefix string
	// DatabaseRolePrefix is the role family of NEW databases
	// (DATABASE_ROLE_PREFIX): <prefix>_admin, _ro, _rw and (Redis) _health.
	// database_rename moves existing databases to these two families.
	DatabaseRolePrefix string
}

// Defaults returns the default names.
func Defaults() Names {
	return Names{
		ConnectNetwork:  "modulo_connect",
		RegistryVolume:  "modulo-registry",
		BuildKitVolume:  "modulo-buildkit",
		GrantsVolume:    "modulo-dbgate-grants",
		ConnectorPrefix: "modulo-cf-",
		AppPrefix:       "modulo-",
		TunnelPrefix:    "modulo-",

		DatabaseNamePrefix: "modulo",
		DatabaseRolePrefix: "modulo",
	}
}

var current atomic.Pointer[Names]

// Get returns the current names (the defaults until Set is called).
func Get() Names {
	if p := current.Load(); p != nil {
		return *p
	}
	return Defaults()
}

// Set replaces the names. Empty fields keep their default.
func Set(n Names) {
	d := Defaults()
	if n.ConnectNetwork == "" {
		n.ConnectNetwork = d.ConnectNetwork
	}
	if n.RegistryVolume == "" {
		n.RegistryVolume = d.RegistryVolume
	}
	if n.BuildKitVolume == "" {
		n.BuildKitVolume = d.BuildKitVolume
	}
	if n.GrantsVolume == "" {
		n.GrantsVolume = d.GrantsVolume
	}
	if n.ConnectorPrefix == "" {
		n.ConnectorPrefix = d.ConnectorPrefix
	}
	if n.AppPrefix == "" {
		n.AppPrefix = d.AppPrefix
	}
	if n.TunnelPrefix == "" {
		n.TunnelPrefix = d.TunnelPrefix
	}
	if n.DatabaseNamePrefix == "" {
		n.DatabaseNamePrefix = d.DatabaseNamePrefix
	}
	if n.DatabaseRolePrefix == "" {
		n.DatabaseRolePrefix = d.DatabaseRolePrefix
	}
	current.Store(&n)
}

// Reset restores the defaults (tests).
func Reset() { current.Store(nil) }
