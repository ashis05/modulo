package deploy

import (
	"context"
	"errors"
	"fmt"

	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/agent/internal/dockerx"
	"github.com/ashis05/modulo/contracts"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// subnetLockKey is the advisory lock that serialises subnet assignment, so two
// first deploys in different projects can't pick the same index.
const subnetLockKey int64 = 0x6d6f64756c6f01 // "modulo" + 01

// ErrNoSubnet means all 254 project subnets are taken.
var ErrNoSubnet = errors.New("all 254 project networks are in use")

// AssignSubnet returns the project's subnet index, giving it the lowest free
// one if it has none. The assignment runs in a transaction that takes the
// advisory lock first.
func AssignSubnet(ctx context.Context, pool *pgxpool.Pool, projectID uuid.UUID) (int, error) {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return 0, fmt.Errorf("begin subnet assignment: %w", err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock($1)", subnetLockKey); err != nil {
		return 0, fmt.Errorf("lock subnet assignment: %w", err)
	}
	q := db.New(tx)
	cur, err := q.GetProjectSubnet(ctx, projectID)
	if err != nil {
		return 0, fmt.Errorf("read project subnet: %w", err)
	}
	if cur.Valid {
		return int(cur.Int32), tx.Commit(ctx)
	}
	got, err := q.AssignProjectSubnet(ctx, projectID)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, ErrNoSubnet
	}
	if err != nil {
		return 0, fmt.Errorf("assign project subnet: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, fmt.Errorf("commit subnet assignment: %w", err)
	}
	return int(got.Int32), nil
}

// EnsureProjectNetwork makes sure proj_<id> exists on its fixed subnet and
// that Traefik is connected to it. The agent itself never joins.
// Connecting is idempotent, so it runs on every call: that also repairs a
// network whose Traefik connection was lost.
func EnsureProjectNetwork(ctx context.Context, dk dockerx.Docker, traefik string, projectID uuid.UUID, subnetIndex int) (name string, created bool, err error) {
	name = dockerx.NetworkName(projectID.String())
	created, err = dk.EnsureNetwork(ctx, dockerx.NetworkSpec{
		ProjectID: projectID.String(), SubnetIndex: subnetIndex,
		Labels: map[string]string{contracts.LabelProject: projectID.String()},
	})
	if err != nil {
		return name, false, fmt.Errorf("ensure network: %w", err)
	}
	if err := dk.ConnectNetwork(ctx, traefik, name); err != nil {
		return name, created, fmt.Errorf("connect traefik: %w", err)
	}
	return name, created, nil
}

// NetworkStore is the slice of the database RemoveProjectNetworkIfUnused needs.
type NetworkStore interface {
	CountInflightDeploymentsForProject(ctx context.Context, arg db.CountInflightDeploymentsForProjectParams) (int64, error)
	ClearProjectSubnet(ctx context.Context, id uuid.UUID) error
}

// RemoveProjectNetworkIfUnused removes proj_<id> and frees its subnet index
// when nothing of the project is left: no container with the modulo.project
// label (an app, a probe, a database or a gateway) and no queued or deploying
// deployment of another app. exceptAppID is the app being deleted; pass
// uuid.Nil when the caller is not an app. Traefik is disconnected first, or
// the removal would fail. removed is false when the network was kept.
func RemoveProjectNetworkIfUnused(ctx context.Context, dk dockerx.Docker, st NetworkStore, traefik string, projectID, exceptAppID uuid.UUID) (removed bool, err error) {
	left, err := dk.ListByLabel(ctx, map[string]string{contracts.LabelProject: projectID.String()})
	if err != nil {
		return false, fmt.Errorf("list project containers: %w", err)
	}
	if len(left) > 0 {
		return false, nil // another app, a database or a gateway still uses the network
	}
	n, err := st.CountInflightDeploymentsForProject(ctx, db.CountInflightDeploymentsForProjectParams{ProjectID: projectID, ID: exceptAppID})
	if err != nil {
		return false, fmt.Errorf("count project deployments: %w", err)
	}
	if n > 0 {
		return false, nil
	}
	net := dockerx.NetworkName(projectID.String())
	if err := dk.DisconnectNetwork(ctx, traefik, net); err != nil {
		return false, fmt.Errorf("disconnect traefik: %w", err)
	}
	if err := dk.RemoveNetwork(ctx, net); err != nil {
		return false, fmt.Errorf("remove network: %w", err)
	}
	if err := st.ClearProjectSubnet(ctx, projectID); err != nil {
		return false, fmt.Errorf("free subnet index: %w", err)
	}
	return true, nil
}
