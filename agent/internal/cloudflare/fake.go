package cloudflare

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"

	"github.com/ashis05/modulo/agent/internal/config"
)

// Fake is an in-memory API for tests. The zero value is ready to use. State
// moves only when a test says so (SetStatus), every call is logged, and any
// method can be made to fail. Safe for concurrent use.
type Fake struct {
	mu sync.Mutex

	// Calls is the ordered log: "Method arg ..." (never a token).
	Calls []string
	// Fail maps a method name to an error returned by every call to it.
	Fail map[string]error
	// FailOnce maps a method name to an error returned by the next call only.
	FailOnce map[string]error

	// Hostnames by id. Create makes status "pending", ssl "pending_validation".
	Hostnames map[string]*CustomHostname
	// Tunnels by id and their configurations and tokens.
	Tunnels map[string]Tunnel
	Configs map[string]TunnelConfig
	// ZoneList is what ListZones and FindZone search.
	ZoneList []Zone
	// Records maps zoneID to record id to input.
	Records map[string]map[string]DNSRecordInput
	// NotConnected lists tunnels with no connector (default: every tunnel is connected).
	NotConnected map[string]bool
	// FallbackOrigin is the CNAME target put in Records of a created hostname (default edge.platform.test).
	FallbackOrigin string

	seq int
}

var _ API = (*Fake)(nil)

// NewFactory returns a Factory that always returns f, so tests can pass the
// fake wherever a Factory is expected.
func (f *Fake) NewFactory() Factory { return func(config.Secret) API { return f } }

func (f *Fake) begin(method string, args ...string) error {
	f.Calls = append(f.Calls, strings.TrimSpace(method+" "+strings.Join(args, " ")))
	if err, ok := f.FailOnce[method]; ok {
		delete(f.FailOnce, method)
		return err
	}
	return f.Fail[method]
}

func (f *Fake) id(prefix string) string {
	f.seq++
	return fmt.Sprintf("%s-%04d", prefix, f.seq)
}

// CallsTo returns the logged calls of one method.
func (f *Fake) CallsTo(method string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, c := range f.Calls {
		if c == method || strings.HasPrefix(c, method+" ") {
			out = append(out, c)
		}
	}
	return out
}

// SetStatus moves a custom hostname, the way Cloudflare would after validation.
func (f *Fake) SetStatus(id, status, sslStatus string, errs ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if h, ok := f.Hostnames[id]; ok {
		h.Status, h.SSLStatus, h.Errors = status, sslStatus, errs
	}
}

// HostnameIDByName finds a created hostname's id (test helper).
func (f *Fake) HostnameIDByName(name string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	for id, h := range f.Hostnames {
		if h.Hostname == name {
			return id
		}
	}
	return ""
}

func (f *Fake) CreateCustomHostname(_ context.Context, zoneID string, in CreateHostnameInput) (CustomHostname, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("CreateCustomHostname", zoneID, in.Hostname); err != nil {
		return CustomHostname{}, err
	}
	if f.Hostnames == nil {
		f.Hostnames = map[string]*CustomHostname{}
	}
	for _, h := range f.Hostnames {
		if h.Hostname == in.Hostname {
			return CustomHostname{}, ErrConflict
		}
	}
	origin := f.FallbackOrigin
	if origin == "" {
		origin = "edge.platform.test"
	}
	h := &CustomHostname{
		ID: f.id("ch"), Hostname: in.Hostname, Status: HostnamePending, SSLStatus: "pending_validation",
		Records: []DNSRecord{
			{Type: "CNAME", Name: in.Hostname, Value: origin},
			{Type: "TXT", Name: "_cf-custom-hostname." + in.Hostname, Value: "ownership-" + f.id("v")},
			{Type: "TXT", Name: "_acme-challenge." + in.Hostname, Value: "dcv-" + f.id("v")},
		},
	}
	f.Hostnames[h.ID] = h
	return *h, nil
}

func (f *Fake) GetCustomHostname(_ context.Context, zoneID, id string) (CustomHostname, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("GetCustomHostname", zoneID, id); err != nil {
		return CustomHostname{}, err
	}
	h, ok := f.Hostnames[id]
	if !ok {
		return CustomHostname{}, ErrNotFound
	}
	return *h, nil
}

func (f *Fake) DeleteCustomHostname(_ context.Context, zoneID, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("DeleteCustomHostname", zoneID, id); err != nil {
		return err
	}
	delete(f.Hostnames, id)
	return nil
}

func (f *Fake) CountCustomHostnames(_ context.Context, zoneID string) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("CountCustomHostnames", zoneID); err != nil {
		return 0, err
	}
	return len(f.Hostnames), nil
}

func (f *Fake) ListCustomHostnames(_ context.Context, zoneID string) ([]CustomHostname, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("ListCustomHostnames", zoneID); err != nil {
		return nil, err
	}
	out := make([]CustomHostname, 0, len(f.Hostnames))
	for _, h := range f.Hostnames {
		out = append(out, *h)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

func (f *Fake) GetTunnelConfig(_ context.Context, accountID, tunnelID string) (TunnelConfig, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("GetTunnelConfig", accountID, tunnelID); err != nil {
		return TunnelConfig{}, err
	}
	c, ok := f.Configs[tunnelID]
	if !ok {
		return TunnelConfig{}, ErrNotFound
	}
	return c, nil
}

func (f *Fake) PutTunnelConfig(_ context.Context, accountID, tunnelID string, cfg TunnelConfig) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("PutTunnelConfig", accountID, tunnelID); err != nil {
		return err
	}
	if f.Configs == nil {
		f.Configs = map[string]TunnelConfig{}
	}
	cfg.Version++
	f.Configs[tunnelID] = cfg
	return nil
}

// FindZone is a longest-suffix match over ZoneList.
func (f *Fake) FindZone(_ context.Context, hostname string) (Zone, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("FindZone", hostname); err != nil {
		return Zone{}, err
	}
	hostname = strings.TrimPrefix(hostname, "*.")
	var best Zone
	for _, z := range f.ZoneList {
		if (hostname == z.Name || strings.HasSuffix(hostname, "."+z.Name)) && len(z.Name) > len(best.Name) {
			best = z
		}
	}
	if best.ID == "" {
		return Zone{}, ErrZoneNotFound
	}
	return best, nil
}

func (f *Fake) ListZones(_ context.Context) ([]Zone, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("ListZones"); err != nil {
		return nil, err
	}
	return append([]Zone(nil), f.ZoneList...), nil
}

func (f *Fake) CreateDNSRecord(_ context.Context, zoneID string, in DNSRecordInput) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("CreateDNSRecord", zoneID, in.Name); err != nil {
		return "", err
	}
	if f.Records == nil {
		f.Records = map[string]map[string]DNSRecordInput{}
	}
	if f.Records[zoneID] == nil {
		f.Records[zoneID] = map[string]DNSRecordInput{}
	}
	for _, r := range f.Records[zoneID] {
		// Like Cloudflare, only A, AAAA and CNAME records at the name block a CNAME here.
		if r.Name == in.Name && (r.Type == "" || r.Type == "A" || r.Type == "AAAA" || r.Type == "CNAME") {
			return "", ErrConflict
		}
	}
	id := f.id("dns")
	f.Records[zoneID][id] = in
	return id, nil
}

func (f *Fake) DeleteDNSRecord(_ context.Context, zoneID, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("DeleteDNSRecord", zoneID, id); err != nil {
		return err
	}
	delete(f.Records[zoneID], id)
	return nil
}

func (f *Fake) CreateTunnel(_ context.Context, accountID, name string) (Tunnel, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("CreateTunnel", accountID, name); err != nil {
		return Tunnel{}, err
	}
	if f.Tunnels == nil {
		f.Tunnels = map[string]Tunnel{}
	}
	t := Tunnel{ID: f.id("tun"), Name: name}
	f.Tunnels[t.ID] = t
	return t, nil
}

// RenameTunnel renames a seeded or created tunnel. A name another tunnel has is ErrConflict.
func (f *Fake) RenameTunnel(_ context.Context, accountID, tunnelID, name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("RenameTunnel", accountID, tunnelID, name); err != nil {
		return err
	}
	t, ok := f.Tunnels[tunnelID]
	if !ok {
		return ErrNotFound
	}
	for id, o := range f.Tunnels {
		if id != tunnelID && o.Name == name {
			return ErrConflict
		}
	}
	t.Name = name
	f.Tunnels[tunnelID] = t
	return nil
}

func (f *Fake) TunnelToken(_ context.Context, accountID, tunnelID string) (config.Secret, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("TunnelToken", accountID, tunnelID); err != nil {
		return config.Secret{}, err
	}
	if _, ok := f.Tunnels[tunnelID]; !ok {
		return config.Secret{}, ErrNotFound
	}
	return config.NewSecret("fake-tunnel-token-" + tunnelID), nil
}

func (f *Fake) DeleteTunnel(_ context.Context, accountID, tunnelID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("DeleteTunnel", accountID, tunnelID); err != nil {
		return err
	}
	delete(f.Tunnels, tunnelID)
	delete(f.Configs, tunnelID)
	return nil
}

// ListDNSRecords returns the seeded or created records with this name.
func (f *Fake) ListDNSRecords(_ context.Context, zoneID, name string) ([]ZoneRecord, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("ListDNSRecords", zoneID, name); err != nil {
		return nil, err
	}
	var out []ZoneRecord
	for id, r := range f.Records[zoneID] {
		if r.Name == name {
			typ := r.Type
			if typ == "" {
				typ = "CNAME"
			}
			out = append(out, ZoneRecord{ID: id, Type: typ, Name: r.Name, Content: r.Content, Comment: r.Comment})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

// VerifyToken succeeds unless Fail["VerifyToken"] says otherwise.
func (f *Fake) VerifyToken(_ context.Context, accountID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.begin("VerifyToken", accountID)
}

// FindTunnelByName finds a created tunnel by name.
func (f *Fake) FindTunnelByName(_ context.Context, accountID, name string) (Tunnel, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("FindTunnelByName", accountID, name); err != nil {
		return Tunnel{}, false, err
	}
	for _, t := range f.Tunnels {
		if t.Name == name {
			return t, true, nil
		}
	}
	return Tunnel{}, false, nil
}

// TunnelConnected is true unless the test listed the tunnel in NotConnected.
func (f *Fake) TunnelConnected(_ context.Context, accountID, tunnelID string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("TunnelConnected", accountID, tunnelID); err != nil {
		return false, err
	}
	if _, ok := f.Tunnels[tunnelID]; !ok {
		return false, ErrNotFound
	}
	return !f.NotConnected[tunnelID], nil
}
