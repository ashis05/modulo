// Package gateway is the per-database gateway for desktop access: a
// WebSocket to TCP bridge to ONE fixed upstream, in front of which every
// connection must present a valid Cloudflare Access token whose email holds an
// open window in grants.json. It holds no secret and never logs a token.
package gateway

import (
	"errors"
	"net"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Config is the gateway's whole configuration. main fills the four required
// fields from the environment; the rest are defaults that tests shorten.
type Config struct {
	Host      string // exact hostname the gateway answers for
	Upstream  string // host:port, the only thing it ever dials
	Issuer    string // https://<team domain>
	Audience  string // the Access application's aud tag
	GrantsDir string // directory holding grants.json and certs.json

	Poll         time.Duration // re-read interval for both files (1 s)
	PingEvery    time.Duration // WebSocket ping interval (20 s)
	PingTimeout  time.Duration // how long a ping may wait for its pong (10 s)
	IdleLimit    time.Duration // byte-idle limit (30 min)
	WriteTimeout time.Duration // one client write may block this long (60 s)
	DialTimeout  time.Duration // upstream dial (5 s)
	MaxPerWindow int           // concurrent connections per window (5)

	Now func() time.Time // clock; nil means time.Now
}

const (
	grantsFile = "grants.json"
	certsFile  = "certs.json"
)

func (c *Config) defaults() {
	if c.Poll <= 0 {
		c.Poll = 1 * time.Second
	}
	if c.PingEvery <= 0 {
		c.PingEvery = 20 * time.Second
	}
	if c.PingTimeout <= 0 {
		c.PingTimeout = 10 * time.Second
	}
	if c.IdleLimit <= 0 {
		c.IdleLimit = 30 * time.Minute
	}
	if c.WriteTimeout <= 0 {
		c.WriteTimeout = 60 * time.Second
	}
	if c.DialTimeout <= 0 {
		c.DialTimeout = 5 * time.Second
	}
	if c.MaxPerWindow <= 0 {
		c.MaxPerWindow = 5
	}
	if c.Now == nil {
		c.Now = time.Now
	}
}

// Validate checks the required values. It never echoes them back.
func (c *Config) Validate() error {
	if c.Host == "" || strings.ContainsAny(c.Host, "/: ") {
		return errors.New("GATEWAY_HOST must be a bare hostname")
	}
	h, p, err := net.SplitHostPort(c.Upstream)
	if err != nil || h == "" {
		return errors.New("UPSTREAM must be host:port")
	}
	if n, err := strconv.Atoi(p); err != nil || (n != 5432 && n != 6379) {
		return errors.New("UPSTREAM port must be 5432 or 6379")
	}
	u, err := url.Parse(c.Issuer)
	if err != nil || u.Scheme != "https" || u.Host == "" || (u.Path != "" && u.Path != "/") || u.RawQuery != "" {
		return errors.New("ACCESS_ISSUER must be https://<team domain>")
	}
	if c.Audience == "" {
		return errors.New("ACCESS_AUD is required")
	}
	if c.GrantsDir == "" {
		return errors.New("grants directory is required")
	}
	return nil
}
