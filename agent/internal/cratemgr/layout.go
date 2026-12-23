package cratemgr

import (
	"context"
	"fmt"
	"time"

	"github.com/ashis05/modulo/agent/internal/garage"
	"github.com/ashis05/modulo/contracts"
)

// EnsureLayout applies the single-node layout if Garage has none. It is idempotent:
// the same code runs on a fresh machine, after a restore and in the dev compose. If
// Garage is down it returns the garage error (the caller logs one line).
func (s *Service) EnsureLayout(ctx context.Context) error {
	if s.Garage == nil {
		return errNotConfigured
	}
	st, err := s.Garage.ClusterStatus(ctx)
	if err != nil {
		return err
	}
	if st.HasRole || st.LayoutVersion >= 1 {
		return nil
	}
	if st.NodeID == "" {
		return &garage.Error{Op: "GetClusterStatus", Kind: garage.KindUnavailable}
	}
	if err := s.Garage.ApplySingleNodeLayout(ctx, st.NodeID, s.LayoutCapacityBytes); err != nil {
		return fmt.Errorf("apply the layout: %w", err)
	}
	s.log().Info("garage layout applied", "capacity_bytes", s.LayoutCapacityBytes)
	return nil
}

// lowDisk reports whether the data volume has less free space than the floor. Garage
// reports the free bytes of its own data partition, so the agent needs no mount.
// Unknown free space (0) is not low.
func (s *Service) lowDisk(ctx context.Context) (bool, error) {
	if s.FreeFloorBytes <= 0 {
		return false, nil
	}
	st, err := s.Garage.ClusterStatus(ctx)
	if err != nil {
		return false, err
	}
	return st.DataAvailable > 0 && st.DataAvailable < s.FreeFloorBytes, nil
}

// diskCacheTTL is how long CheckDisk reuses one Garage answer, so a burst of part
// requests does not call Garage each time.
const diskCacheTTL = 15 * time.Second

// CheckDisk refuses with low_disk when Garage's free space is below FreeFloorBytes. The
// answer is cached for diskCacheTTL. A Garage error is returned as is (the upload
// could not proceed anyway).
func (s *Service) CheckDisk(ctx context.Context) error {
	if s.FreeFloorBytes <= 0 {
		return nil
	}
	s.diskMu.Lock()
	if !s.diskAt.IsZero() && s.now().Sub(s.diskAt) < diskCacheTTL {
		low := s.diskLow
		s.diskMu.Unlock()
		if low {
			return errLowDisk
		}
		return nil
	}
	s.diskMu.Unlock()
	low, err := s.lowDisk(ctx)
	if err != nil {
		return err
	}
	s.diskMu.Lock()
	s.diskAt, s.diskLow = s.now(), low
	s.diskMu.Unlock()
	if low {
		return errLowDisk
	}
	return nil
}

var errLowDisk = &codeError{code: contracts.CrateErrLowDisk}
