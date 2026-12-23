package cloudflare

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strconv"
)

const (
	hostnamesRoute = "/zones/%s/custom_hostnames"
	hostnameRoute  = "/zones/%s/custom_hostnames/%s"
)

// Parsed tolerantly: only fields the agent uses, every one optional. Shapes
// that could not be confirmed without a token (list result_info, the exact
// validation_records keys for http/txt methods, error entry shape) must not
// break decoding, so lists of "errors" accept strings or {message} objects.
type hostnameWire struct {
	ID                    string          `json:"id"`
	Hostname              string          `json:"hostname"`
	Status                string          `json:"status"`
	VerificationErrors    json.RawMessage `json:"verification_errors"`
	OwnershipVerification *struct {
		Name  string `json:"name"`
		Value string `json:"value"`
	} `json:"ownership_verification"`
	SSL *struct {
		Status           string          `json:"status"`
		ValidationErrors json.RawMessage `json:"validation_errors"`
		Records          []struct {
			TxtName     string `json:"txt_name"`
			TxtValue    string `json:"txt_value"`
			Cname       string `json:"cname"`
			CnameTarget string `json:"cname_target"`
		} `json:"validation_records"`
	} `json:"ssl"`
}

// messages reads an array of strings or of {message: "..."} objects.
func messages(raw json.RawMessage) []string {
	if len(raw) == 0 {
		return nil
	}
	var items []json.RawMessage
	if json.Unmarshal(raw, &items) != nil {
		return nil
	}
	var out []string
	for _, it := range items {
		var s string
		if json.Unmarshal(it, &s) == nil && s != "" {
			out = append(out, s)
			continue
		}
		var o struct {
			Message string `json:"message"`
		}
		if json.Unmarshal(it, &o) == nil && o.Message != "" {
			out = append(out, o.Message)
		}
	}
	return out
}

func (c *Client) toHostname(w hostnameWire) CustomHostname {
	h := CustomHostname{ID: w.ID, Hostname: w.Hostname, Status: w.Status}
	h.Errors = append(h.Errors, messages(w.VerificationErrors)...)
	if c.fallback != "" {
		h.Records = append(h.Records, DNSRecord{Type: "CNAME", Name: w.Hostname, Value: c.fallback})
	}
	if o := w.OwnershipVerification; o != nil && o.Name != "" && o.Value != "" {
		h.Records = append(h.Records, DNSRecord{Type: "TXT", Name: o.Name, Value: o.Value})
	}
	if s := w.SSL; s != nil {
		h.SSLStatus = s.Status
		h.Errors = append(h.Errors, messages(s.ValidationErrors)...)
		for _, r := range s.Records {
			if r.TxtName != "" && r.TxtValue != "" {
				h.Records = append(h.Records, DNSRecord{Type: "TXT", Name: r.TxtName, Value: r.TxtValue})
			}
			if r.Cname != "" && r.CnameTarget != "" {
				h.Records = append(h.Records, DNSRecord{Type: "CNAME", Name: r.Cname, Value: r.CnameTarget})
			}
		}
	}
	return h
}

func (c *Client) CreateCustomHostname(ctx context.Context, zoneID string, in CreateHostnameInput) (CustomHostname, error) {
	body := map[string]any{
		"hostname": in.Hostname,
		"ssl": map[string]any{
			"method":   "txt",
			"type":     "dv",
			"settings": map[string]any{"min_tls_version": "1.2"},
		},
	}
	env, err := c.call(ctx, http.MethodPost, hostnamesRoute, []string{zoneID}, nil, body)
	if err != nil {
		return CustomHostname{}, err
	}
	var w hostnameWire
	if err := decodeResult(http.MethodPost, hostnamesRoute, env, &w); err != nil {
		return CustomHostname{}, err
	}
	return c.toHostname(w), nil
}

func (c *Client) GetCustomHostname(ctx context.Context, zoneID, id string) (CustomHostname, error) {
	env, err := c.call(ctx, http.MethodGet, hostnameRoute, []string{zoneID, id}, nil, nil)
	if err != nil {
		return CustomHostname{}, err
	}
	var w hostnameWire
	if err := decodeResult(http.MethodGet, hostnameRoute, env, &w); err != nil {
		return CustomHostname{}, err
	}
	return c.toHostname(w), nil
}

func (c *Client) DeleteCustomHostname(ctx context.Context, zoneID, id string) error {
	_, err := c.call(ctx, http.MethodDelete, hostnameRoute, []string{zoneID, id}, nil, nil)
	if isNotFound(err) {
		return nil
	}
	return err
}

// CountCustomHostnames reads result_info.total_count. Cloudflare allows
// per_page 5 at the least, so 5 is used.
func (c *Client) CountCustomHostnames(ctx context.Context, zoneID string) (int, error) {
	q := url.Values{"per_page": {"5"}, "page": {"1"}}
	env, err := c.call(ctx, http.MethodGet, hostnamesRoute, []string{zoneID}, q, nil)
	if err != nil {
		return 0, err
	}
	return env.ResultInfo.TotalCount, nil
}

// ListCustomHostnames pages through every custom hostname (at most 100 pages).
func (c *Client) ListCustomHostnames(ctx context.Context, zoneID string) ([]CustomHostname, error) {
	var out []CustomHostname
	for page := 1; page <= 100; page++ {
		q := url.Values{"per_page": {"100"}, "page": {strconv.Itoa(page)}}
		env, err := c.call(ctx, http.MethodGet, hostnamesRoute, []string{zoneID}, q, nil)
		if err != nil {
			return nil, err
		}
		var ws []hostnameWire
		if err := decodeResult(http.MethodGet, hostnamesRoute, env, &ws); err != nil {
			return nil, err
		}
		for _, w := range ws {
			out = append(out, c.toHostname(w))
		}
		if len(ws) == 0 || (env.ResultInfo.TotalPages > 0 && page >= env.ResultInfo.TotalPages) || (env.ResultInfo.TotalPages == 0 && len(ws) < 100) {
			break
		}
	}
	return out, nil
}
