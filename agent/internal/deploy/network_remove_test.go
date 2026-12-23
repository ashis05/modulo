package deploy

import (
	"context"
	"testing"

	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/agent/internal/dockerx"
	"github.com/ashis05/modulo/contracts"
	"github.com/google/uuid"
)

type netStore struct {
	inflight int64
	cleared  bool
}

func (s *netStore) CountInflightDeploymentsForProject(context.Context, db.CountInflightDeploymentsForProjectParams) (int64, error) {
	return s.inflight, nil
}
func (s *netStore) ClearProjectSubnet(context.Context, uuid.UUID) error { s.cleared = true; return nil }

func TestRemoveProjectNetworkIfUnused(t *testing.T) {
	ctx := context.Background()
	pid := uuid.New()
	net := dockerx.NetworkName(pid.String())

	f := &dockerx.Fake{}
	_, _ = f.EnsureNetwork(ctx, dockerx.NetworkSpec{ProjectID: pid.String(), SubnetIndex: 3})
	// A database container (no modulo.app label) keeps the network.
	f.Containers = map[string]*dockerx.FakeContainer{"modulo-db-x": {ID: "1", Running: true, Networks: map[string]bool{net: true},
		Spec: dockerx.ContainerSpec{Labels: map[string]string{contracts.LabelProject: pid.String(), contracts.LabelDatabase: "d"}}}}
	st := &netStore{}
	removed, err := RemoveProjectNetworkIfUnused(ctx, f, st, "traefik", pid, uuid.Nil)
	if err != nil || removed || st.cleared {
		t.Fatalf("a database must keep the network: removed=%v cleared=%v err=%v", removed, st.cleared, err)
	}
	// In-flight deployment keeps it.
	delete(f.Containers, "modulo-db-x")
	st.inflight = 1
	if removed, _ = RemoveProjectNetworkIfUnused(ctx, f, st, "traefik", pid, uuid.Nil); removed {
		t.Fatal("an in-flight deployment must keep the network")
	}
	st.inflight = 0
	removed, err = RemoveProjectNetworkIfUnused(ctx, f, st, "traefik", pid, uuid.Nil)
	if err != nil || !removed || !st.cleared {
		t.Fatalf("removed=%v cleared=%v err=%v", removed, st.cleared, err)
	}
	if _, ok := f.Networks[net]; ok {
		t.Fatal("network still there")
	}
}
