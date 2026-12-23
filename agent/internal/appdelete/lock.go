package appdelete

import (
	"context"
	"fmt"

	"github.com/ashis05/modulo/agent/internal/keylock"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

// PoolLocker takes the per-app advisory lock the deploy job uses
// ("deploy:<app id>") on the shared lock connection, so a delete never runs
// alongside a deploy of the same app and holds no pool connection while it does.
type PoolLocker struct{ Pool *pgxpool.Pool }

func (l PoolLocker) LockApp(ctx context.Context, appID uuid.UUID) (func(), error) {
	_, unlock, err := keylock.Lock(ctx, l.Pool, "deploy:"+appID.String())
	if err != nil {
		return nil, fmt.Errorf("lock: %w", err)
	}
	return unlock, nil
}
