//go:build integration || probe

package dockerx_test

import (
	"context"
	"math/rand/v2"

	"github.com/ashis05/modulo/agent/internal/dockerx"
)

// ensureFreeNetwork creates the project network on a random /24 in [lo, lo+n),
// trying other indexes when a leftover network already holds the range.
func ensureFreeNetwork(ctx context.Context, d *dockerx.Client, project string, lo, n int) error {
	var err error
	for i := 0; i < 10; i++ {
		if _, err = d.EnsureNetwork(ctx, dockerx.NetworkSpec{ProjectID: project, SubnetIndex: lo + rand.IntN(n)}); err == nil {
			return nil
		}
	}
	return err
}
