package dockerx

// This file maps the database ContainerSpec fields (Healthcheck, ShmSize,
// StopTimeout, Mount.Subpath) into the Docker create request, and reads a
// container's health back. Client.create calls applyDBFields and mountFor.

import (
	"strings"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
)

// applyDBFields maps these fields onto the request. A zero or nil field
// leaves the image's or the daemon's default.
func applyDBFields(cfg *container.Config, hc *container.HostConfig, spec ContainerSpec) {
	if h := spec.Healthcheck; h != nil {
		cfg.Healthcheck = &container.HealthConfig{
			Test: h.Test, Interval: h.Interval, Timeout: h.Timeout,
			Retries: h.Retries, StartPeriod: h.StartPeriod,
		}
	}
	if spec.ShmSize > 0 {
		hc.ShmSize = spec.ShmSize
	}
	if spec.StopTimeout != nil {
		secs := int(spec.StopTimeout.Seconds())
		cfg.StopTimeout = &secs
	}
}

// mountFor maps one Mount. An absolute source is a host path (bind); anything
// else is a named volume, optionally restricted to a subpath.
func mountFor(m Mount) mount.Mount {
	if strings.HasPrefix(m.Source, "/") {
		return mount.Mount{Type: mount.TypeBind, Source: m.Source, Target: m.Target, ReadOnly: m.ReadOnly}
	}
	out := mount.Mount{Type: mount.TypeVolume, Source: m.Source, Target: m.Target, ReadOnly: m.ReadOnly}
	if m.Subpath != "" {
		out.VolumeOptions = &mount.VolumeOptions{Subpath: m.Subpath}
	}
	return out
}

// healthStatus is the Docker health status, or "" without a health check.
func healthStatus(s *container.State) string {
	if s == nil || s.Health == nil || s.Health.Status == container.NoHealthcheck {
		return ""
	}
	return string(s.Health.Status)
}
