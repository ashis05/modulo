package dockerx

import (
	"context"
	"fmt"

	"github.com/moby/moby/client"
)

// DiskUsage asks the daemon for images, containers, the daemon's own build cache
// and volumes (the numbers equal `docker system df`). Per-volume sizes
// need the verbose form, which is asked for volumes ONLY: asking for everything
// verbose would list every image and container. The volumes total
// includes the modulo-buildkit volume, which is Modulo's real build cache; the
// daemon's own "build cache" is a different, unused one. That is why per-volume
// bytes are returned (VolumeBytes), so the caller can tell them apart.
func (d *Client) DiskUsage(ctx context.Context) (DiskUsage, error) {
	main, err := d.c.DiskUsage(ctx, client.DiskUsageOptions{Images: true, Containers: true, BuildCache: true})
	if err != nil {
		return DiskUsage{}, fmt.Errorf("docker disk usage: %w", err)
	}
	vols, err := d.c.DiskUsage(ctx, client.DiskUsageOptions{Volumes: true, Verbose: true})
	if err != nil {
		return DiskUsage{}, fmt.Errorf("docker volume usage: %w", err)
	}
	out := DiskUsage{
		ImagesBytes:     main.Images.TotalSize,
		BuildCacheBytes: main.BuildCache.TotalSize,
		ContainersBytes: main.Containers.TotalSize,
		VolumesBytes:    vols.Volumes.TotalSize,
		VolumeBytes:     map[string]int64{},
	}
	for _, v := range vols.Volumes.Items {
		if v.UsageData != nil && v.UsageData.Size >= 0 {
			out.VolumeBytes[v.Name] = v.UsageData.Size
		}
	}
	return out, nil
}
