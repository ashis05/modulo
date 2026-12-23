package snapshot

import (
	"context"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
)

// DeleteForDatabase removes the files of every snapshot of a database. The
// delete_database job calls it just before the database row goes (the rows go
// with the cascade). A file that cannot be removed is left to the sweeper, so a
// failure here is reported but must never block the delete.
func (m *Manager) DeleteForDatabase(ctx context.Context, databaseID uuid.UUID) error {
	names, err := m.d.Q.ListSnapshotFilesForDatabase(ctx, databaseID)
	if err != nil {
		return err
	}
	m.removeAll(namesOf(names))
	return nil
}

// DeleteForApp is DeleteForDatabase for an app's snapshots (the delete_app job).
func (m *Manager) DeleteForApp(ctx context.Context, appID uuid.UUID) error {
	names, err := m.d.Q.ListSnapshotFilesForApp(ctx, appID)
	if err != nil {
		return err
	}
	m.removeAll(namesOf(names))
	return nil
}

func (m *Manager) removeAll(names []string) {
	mu.Lock()
	defer mu.Unlock()
	for _, n := range names {
		m.removeFile(n)
	}
}

func namesOf(t []pgtype.Text) []string {
	out := make([]string, 0, len(t))
	for _, x := range t {
		if x.Valid {
			out = append(out, x.String)
		}
	}
	return out
}
