package garage

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/ashis05/modulo/agent/internal/secrets"
)

// maxBody is the most the client reads of any response.
const maxBody = 4 << 20

// Client is the admin API over HTTP. Parameters for ids go in the query string,
// the rest in a JSON body (Garage v2).
type Client struct {
	base  string
	token secrets.Secret
	hc    *http.Client
}

var _ Admin = (*Client)(nil)

// NewClient returns a client for base (http://garage:3903). The token is sent as a
// bearer header and nowhere else. hc may be nil.
func NewClient(base string, token secrets.Secret, hc *http.Client) (*Client, error) {
	u, err := url.Parse(strings.TrimRight(strings.TrimSpace(base), "/"))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil {
		return nil, errors.New("garage admin URL must be an http(s) URL without credentials")
	}
	if token.Value() == "" {
		return nil, errors.New("garage admin token is empty")
	}
	if hc == nil {
		hc = &http.Client{Timeout: 30 * time.Second}
	}
	return &Client{base: u.String(), token: token, hc: hc}, nil
}

// do sends one request and decodes the JSON answer into out (nil to drop it).
// Anything that goes wrong becomes an *Error. The response body is never part of one.
func (c *Client) do(ctx context.Context, op, method, path string, query url.Values, in, out any) error {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return &Error{Op: op, Kind: KindBadRequest}
		}
		body = bytes.NewReader(b)
	}
	u := c.base + path
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, method, u, body)
	if err != nil {
		return &Error{Op: op, Kind: KindBadRequest}
	}
	req.Header.Set("Authorization", "Bearer "+c.token.Value())
	req.Header.Set("Accept", "application/json")
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		// The transport error would carry the URL; keep only whether the caller gave up.
		e := &Error{Op: op, Kind: KindUnavailable}
		if ctxErr := ctx.Err(); ctxErr != nil {
			e.cause = ctxErr
		}
		return e
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil {
		e := &Error{Op: op, Kind: KindUnavailable, Status: resp.StatusCode}
		if ctxErr := ctx.Err(); ctxErr != nil {
			e.cause = ctxErr
		}
		return e
	}
	if len(raw) > maxBody {
		return &Error{Op: op, Kind: KindTooLarge, Status: resp.StatusCode}
	}
	if resp.StatusCode/100 != 2 {
		return mapStatus(op, resp.StatusCode, raw)
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return &Error{Op: op, Kind: KindUnavailable, Status: resp.StatusCode}
	}
	return nil
}

// mapStatus turns an error answer into a Kind. Garage's JSON "code" is read for the
// mapping only; neither it nor the message is kept.
func mapStatus(op string, status int, raw []byte) *Error {
	var eb struct {
		Code string `json:"code"`
	}
	_ = json.Unmarshal(raw, &eb)
	e := &Error{Op: op, Status: status}
	switch {
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		e.Kind = KindUnauthorized
	case status == http.StatusNotFound:
		e.Kind = KindNotFound
	case status == http.StatusConflict:
		e.Kind = KindConflict
	case eb.Code == "BucketNotEmpty":
		e.Kind = KindBucketNotEmpty
	case eb.Code == "KeyAlreadyExists" || eb.Code == "BucketAlreadyExists":
		e.Kind = KindConflict
	case eb.Code == "NoSuchBucket" || eb.Code == "NoSuchAccessKey":
		e.Kind = KindNotFound
	case status >= 400 && status < 500:
		e.Kind = KindBadRequest
	default:
		// 5xx, including "Layout not ready" on a node with no layout yet.
		e.Kind = KindUnavailable
	}
	return e
}

type statusNode struct {
	ID   string `json:"id"`
	Role *struct {
		Zone string `json:"zone"`
	} `json:"role"`
	DataPartition *struct {
		Available int64 `json:"available"`
		Total     int64 `json:"total"`
	} `json:"dataPartition"`
}

func (c *Client) ClusterStatus(ctx context.Context) (ClusterStatus, error) {
	var r struct {
		LayoutVersion int          `json:"layoutVersion"`
		Nodes         []statusNode `json:"nodes"`
	}
	if err := c.do(ctx, "GetClusterStatus", http.MethodGet, "/v2/GetClusterStatus", nil, nil, &r); err != nil {
		return ClusterStatus{}, err
	}
	s := ClusterStatus{LayoutVersion: r.LayoutVersion}
	if len(r.Nodes) > 0 {
		n := r.Nodes[0]
		s.NodeID = n.ID
		s.HasRole = n.Role != nil
		if n.DataPartition != nil {
			s.DataAvailable, s.DataTotal = n.DataPartition.Available, n.DataPartition.Total
		}
	}
	return s, nil
}

func (c *Client) ApplySingleNodeLayout(ctx context.Context, nodeID string, capacityBytes int64) error {
	var staged struct {
		Version int `json:"version"`
	}
	in := map[string]any{"roles": []any{map[string]any{
		"id": nodeID, "zone": "dc1", "capacity": capacityBytes, "tags": []string{"modulo"},
	}}}
	if err := c.do(ctx, "UpdateClusterLayout", http.MethodPost, "/v2/UpdateClusterLayout", nil, in, &staged); err != nil {
		return err
	}
	return c.do(ctx, "ApplyClusterLayout", http.MethodPost, "/v2/ApplyClusterLayout", nil, map[string]any{"version": staged.Version + 1}, nil)
}

type bucketJSON struct {
	ID                             string   `json:"id"`
	GlobalAliases                  []string `json:"globalAliases"`
	Objects                        int64    `json:"objects"`
	Bytes                          int64    `json:"bytes"`
	UnfinishedMultipartUploads     int64    `json:"unfinishedMultipartUploads"`
	UnfinishedMultipartUploadBytes int64    `json:"unfinishedMultipartUploadBytes"`
	Quotas                         struct {
		MaxSize    *int64 `json:"maxSize"`
		MaxObjects *int64 `json:"maxObjects"`
	} `json:"quotas"`
	Keys []struct {
		AccessKeyID string      `json:"accessKeyId"`
		Name        string      `json:"name"`
		Permissions Permissions `json:"permissions"`
	} `json:"keys"`
}

func (b bucketJSON) bucket() Bucket {
	out := Bucket{
		ID: b.ID, GlobalAliases: b.GlobalAliases, Objects: b.Objects, Bytes: b.Bytes,
		UnfinishedMultipartUploads:     b.UnfinishedMultipartUploads,
		UnfinishedMultipartUploadBytes: b.UnfinishedMultipartUploadBytes,
		MaxSize:                        b.Quotas.MaxSize, MaxObjects: b.Quotas.MaxObjects,
	}
	for _, k := range b.Keys {
		out.Keys = append(out.Keys, BucketKey{AccessKeyID: k.AccessKeyID, Name: k.Name, Perms: k.Permissions})
	}
	return out
}

func (c *Client) CreateBucket(ctx context.Context, globalAlias string) (Bucket, error) {
	var r bucketJSON
	if err := c.do(ctx, "CreateBucket", http.MethodPost, "/v2/CreateBucket", nil, map[string]any{"globalAlias": globalAlias}, &r); err != nil {
		return Bucket{}, err
	}
	return r.bucket(), nil
}

func (c *Client) GetBucket(ctx context.Context, id string) (Bucket, error) {
	var r bucketJSON
	if err := c.do(ctx, "GetBucketInfo", http.MethodGet, "/v2/GetBucketInfo", url.Values{"id": {id}}, nil, &r); err != nil {
		return Bucket{}, err
	}
	return r.bucket(), nil
}

func (c *Client) GetBucketByAlias(ctx context.Context, alias string) (Bucket, error) {
	var r bucketJSON
	if err := c.do(ctx, "GetBucketInfo", http.MethodGet, "/v2/GetBucketInfo", url.Values{"globalAlias": {alias}}, nil, &r); err != nil {
		return Bucket{}, err
	}
	return r.bucket(), nil
}

func (c *Client) SetQuotas(ctx context.Context, id string, maxSize, maxObjects *int64) error {
	in := map[string]any{"quotas": map[string]any{"maxSize": maxSize, "maxObjects": maxObjects}}
	return c.do(ctx, "UpdateBucket", http.MethodPost, "/v2/UpdateBucket", url.Values{"id": {id}}, in, nil)
}

func (c *Client) DeleteBucket(ctx context.Context, id string) error {
	return c.do(ctx, "DeleteBucket", http.MethodPost, "/v2/DeleteBucket", url.Values{"id": {id}}, nil, nil)
}

func (c *Client) ImportKey(ctx context.Context, name, id string, secret secrets.Secret) error {
	in := map[string]any{"name": name, "accessKeyId": id, "secretAccessKey": secret.Value()}
	return c.do(ctx, "ImportKey", http.MethodPost, "/v2/ImportKey", nil, in, nil)
}

func (c *Client) GetKey(ctx context.Context, id string, withSecret bool) (Key, error) {
	q := url.Values{"id": {id}}
	if withSecret {
		q.Set("showSecretKey", "true")
	}
	var r struct {
		AccessKeyID     string `json:"accessKeyId"`
		Name            string `json:"name"`
		SecretAccessKey string `json:"secretAccessKey"`
		Buckets         []struct {
			ID string `json:"id"`
		} `json:"buckets"`
	}
	if err := c.do(ctx, "GetKeyInfo", http.MethodGet, "/v2/GetKeyInfo", q, nil, &r); err != nil {
		return Key{}, err
	}
	k := Key{AccessKeyID: r.AccessKeyID, Name: r.Name}
	if r.SecretAccessKey != "" {
		k.Secret, k.HasSecret = secrets.NewSecret(r.SecretAccessKey), true
	}
	for _, b := range r.Buckets {
		k.Buckets = append(k.Buckets, b.ID)
	}
	return k, nil
}

func (c *Client) ListKeys(ctx context.Context) ([]KeySummary, error) {
	var r []struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	}
	if err := c.do(ctx, "ListKeys", http.MethodGet, "/v2/ListKeys", nil, nil, &r); err != nil {
		return nil, err
	}
	out := make([]KeySummary, len(r))
	for i, k := range r {
		out[i] = KeySummary{ID: k.ID, Name: k.Name}
	}
	return out, nil
}

func (c *Client) DeleteKey(ctx context.Context, id string) error {
	return c.do(ctx, "DeleteKey", http.MethodPost, "/v2/DeleteKey", url.Values{"id": {id}}, nil, nil)
}

func (c *Client) AllowBucketKey(ctx context.Context, bucketID, keyID string, p Permissions) error {
	return c.bucketKey(ctx, "AllowBucketKey", bucketID, keyID, p)
}

func (c *Client) DenyBucketKey(ctx context.Context, bucketID, keyID string, p Permissions) error {
	return c.bucketKey(ctx, "DenyBucketKey", bucketID, keyID, p)
}

func (c *Client) bucketKey(ctx context.Context, op, bucketID, keyID string, p Permissions) error {
	in := map[string]any{"bucketId": bucketID, "accessKeyId": keyID, "permissions": p}
	return c.do(ctx, op, http.MethodPost, "/v2/"+op, nil, in, nil)
}

// String never prints the token.
func (c *Client) String() string { return fmt.Sprintf("garage.Client(%s)", c.base) }
