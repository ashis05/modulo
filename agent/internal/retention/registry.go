package retention

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/ashis05/modulo/agent/internal/config"
)

// manifestAccept lists every manifest type BuildKit and Docker may have pushed,
// so the registry returns the stored digest instead of converting.
const manifestAccept = "application/vnd.oci.image.manifest.v1+json, " +
	"application/vnd.oci.image.index.v1+json, " +
	"application/vnd.docker.distribution.manifest.v2+json, " +
	"application/vnd.docker.distribution.manifest.list.v2+json"

// Registry is the small slice of the registry v2 API retention needs.
type Registry struct {
	// Base is the registry URL, e.g. http://registry:5000.
	Base     string
	User     string
	Password config.Secret
	HTTP     *http.Client
}

func (r *Registry) client() *http.Client {
	if r.HTTP != nil {
		return r.HTTP
	}
	return &http.Client{Timeout: 30 * time.Second}
}

func (r *Registry) do(ctx context.Context, method, path string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(r.Base, "/")+path, nil)
	if err != nil {
		return nil, fmt.Errorf("build registry request: %w", err)
	}
	req.Header.Set("Accept", manifestAccept)
	if r.User != "" {
		req.SetBasicAuth(r.User, r.Password.Value())
	}
	resp, err := r.client().Do(req)
	if err != nil {
		return nil, fmt.Errorf("registry %s %s: %w", method, path, err)
	}
	return resp, nil
}

// Manifest is what retention needs to know about a tag.
type Manifest struct {
	Digest string
	// Size is the sum of the config and layer sizes: an upper bound on the
	// space freed, since layers shared with other images are not freed.
	Size int64
}

// Lookup returns the manifest a tag points to. found is false for a tag or
// repository the registry does not have.
func (r *Registry) Lookup(ctx context.Context, repo, tag string) (m Manifest, found bool, err error) {
	resp, err := r.do(ctx, http.MethodGet, "/v2/"+repo+"/manifests/"+tag)
	if err != nil {
		return Manifest{}, false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return Manifest{}, false, nil
	}
	if resp.StatusCode != http.StatusOK {
		return Manifest{}, false, fmt.Errorf("registry GET manifest %s:%s: HTTP %d", repo, tag, resp.StatusCode)
	}
	m.Digest = resp.Header.Get("Docker-Content-Digest")
	if m.Digest == "" {
		return Manifest{}, false, fmt.Errorf("registry returned no digest for %s:%s", repo, tag)
	}
	var body struct {
		Config struct {
			Size int64 `json:"size"`
		} `json:"config"`
		Layers []struct {
			Size int64 `json:"size"`
		} `json:"layers"`
	}
	if raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20)); err == nil && json.Unmarshal(raw, &body) == nil {
		m.Size = body.Config.Size
		for _, l := range body.Layers {
			m.Size += l.Size
		}
	}
	return m, true, nil
}

// DeleteManifest deletes a manifest by digest, which also untags every tag
// that points to it. A manifest that is already gone is success.
func (r *Registry) DeleteManifest(ctx context.Context, repo, digest string) error {
	resp, err := r.do(ctx, http.MethodDelete, "/v2/"+repo+"/manifests/"+digest)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusAccepted, http.StatusOK, http.StatusNoContent, http.StatusNotFound:
		return nil
	case http.StatusMethodNotAllowed:
		return errors.New("registry delete is disabled (set REGISTRY_STORAGE_DELETE_ENABLED=true)")
	default:
		return fmt.Errorf("registry DELETE manifest %s@%s: HTTP %d", repo, digest, resp.StatusCode)
	}
}

// Up reports whether /v2/ answers (200, or 401 when auth is on).
func (r *Registry) Up(ctx context.Context) bool {
	resp, err := r.do(ctx, http.MethodGet, "/v2/")
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	return resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusUnauthorized
}
