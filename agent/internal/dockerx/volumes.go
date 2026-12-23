package dockerx

import (
	"context"
	"fmt"
	"sort"
	"strings"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/moby/moby/client"
)

// EnsureVolume creates a named volume with the labels if it is missing. The
// daemon treats a create of an existing name as success and keeps the volume
// it has, so this is idempotent.
func (d *Client) EnsureVolume(ctx context.Context, name string, labels map[string]string) error {
	if name == "" {
		return fmt.Errorf("ensure volume: empty name")
	}
	if _, err := d.c.VolumeCreate(ctx, client.VolumeCreateOptions{Name: name, Labels: labels}); err != nil {
		return fmt.Errorf("create volume %s: %w", name, err)
	}
	// Creating a volume that exists returns the existing one and ignores the
	// labels. A volume that only has the right name could hold anything, so
	// check it is ours before anything mounts it.
	res, err := d.c.VolumeInspect(ctx, name, client.VolumeInspectOptions{})
	if err != nil {
		return fmt.Errorf("inspect volume %s: %w", name, err)
	}
	if missing := missingLabels(res.Volume.Labels, labels); len(missing) > 0 {
		return fmt.Errorf("volume %s exists but its label %s does not match; refusing to use it", name, strings.Join(missing, ", "))
	}
	return nil
}

// VolumeExists reports whether a named volume exists.
func (d *Client) VolumeExists(ctx context.Context, name string) (bool, error) {
	_, err := d.c.VolumeInspect(ctx, name, client.VolumeInspectOptions{})
	switch {
	case err == nil:
		return true, nil
	case cerrdefs.IsNotFound(err):
		return false, nil
	}
	return false, fmt.Errorf("inspect volume %s: %w", name, err)
}

// RemoveVolume removes a volume only when it has every label in requireLabel
// (an empty value means the key must exist, whatever its value). Without
// labels to require it refuses, so no caller can drop the check by passing
// nil. A missing volume is success; a volume in use is an error.
func (d *Client) RemoveVolume(ctx context.Context, name string, requireLabel map[string]string) error {
	if len(requireLabel) == 0 {
		return fmt.Errorf("remove volume %s: refusing without a required label", name)
	}
	res, err := d.c.VolumeInspect(ctx, name, client.VolumeInspectOptions{})
	if cerrdefs.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("inspect volume %s: %w", name, err)
	}
	if missing := missingLabels(res.Volume.Labels, requireLabel); len(missing) > 0 {
		return fmt.Errorf("remove volume %s: refused, missing label %s", name, strings.Join(missing, ", "))
	}
	if _, err := d.c.VolumeRemove(ctx, name, client.VolumeRemoveOptions{}); err != nil && !cerrdefs.IsNotFound(err) {
		return fmt.Errorf("remove volume %s: %w", name, err)
	}
	return nil
}

// missingLabels lists the required label keys the volume lacks or has with another value.
func missingLabels(have, want map[string]string) []string {
	var out []string
	for k, v := range want {
		if got, ok := have[k]; !ok || (v != "" && got != v) {
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out
}

// VolumeSizes returns bytes used per volume that has the label key. It asks
// the daemon for volumes only (API 1.42 and newer take a type filter): the
// unrestricted call walks images, containers and build cache and took 2.6 s in
// a measurement, against 0.09 s. Never switch it to the full call.
func (d *Client) VolumeSizes(ctx context.Context, labelKey string) (map[string]int64, error) {
	res, err := d.c.DiskUsage(ctx, client.DiskUsageOptions{Volumes: true, Verbose: true})
	if err != nil {
		return nil, fmt.Errorf("volume disk usage: %w", err)
	}
	out := map[string]int64{}
	for _, v := range res.Volumes.Items {
		if _, ok := v.Labels[labelKey]; !ok {
			continue
		}
		if v.UsageData == nil || v.UsageData.Size < 0 {
			continue // size not available for this volume
		}
		out[v.Name] = v.UsageData.Size
	}
	return out, nil
}
