package snapshot

import (
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"os"

	"github.com/google/uuid"

	"github.com/ashis05/modulo/agent/internal/backup"
	"github.com/ashis05/modulo/contracts"
)

// Info is what a ready snapshot says about itself.
type Info struct {
	ID, DatabaseID, AppID, ProjectID uuid.UUID
	Kind                             contracts.SnapshotKind
	Bytes, PlainBytes                int64
	PgMajor                          int
}

// Opened is a verified snapshot: Reader yields the plaintext pg_dump archive.
// Close it. The plaintext lives only in the reader's buffer, never on disk.
type Opened struct {
	Info
	Reader io.ReadCloser
}

type openedReader struct {
	io.Reader
	f *os.File
}

func (o *openedReader) Close() error { return o.f.Close() }

// Open checks a snapshot and returns its plaintext as a stream, for the restore
// helper's stdin. It is refused unless the row is ready, the file is there,
// its sha256 matches the row (snapshot_corrupt), and the agent's key is the one it
// was encrypted to (key_mismatch). Errors are *Error with the contracts.ReleaseErr*
// codes no_snapshot, snapshot_corrupt, key_mismatch.
//
// The caller must check ownership (the snapshot belongs to a database linked to
// the app in the job, in the project in the job) with Info before using it.
func (m *Manager) Open(ctx context.Context, id uuid.UUID) (*Opened, error) {
	if m.d.Q == nil || m.d.Secrets == nil {
		return nil, fail(CodeNotConfigured)
	}
	row, err := m.d.Q.GetSnapshot(ctx, id)
	if err != nil {
		return nil, fail(contracts.ReleaseErrNoSnapshot)
	}
	if row.Status != string(contracts.SnapshotReady) || !row.FileName.Valid || !row.Sha256.Valid || !row.KeyID.Valid || !row.Bytes.Valid {
		return nil, fail(contracts.ReleaseErrNoSnapshot)
	}
	ident, err := m.d.Secrets.AgeIdentity()
	if err != nil {
		return nil, fail(CodeNoKey)
	}
	if backup.Fingerprint(ident.Recipient().String()) != row.KeyID.String {
		return nil, fail(contracts.ReleaseErrKeyMismatch)
	}
	p, err := pathIn(m.cfg.Dir, row.FileName.String)
	if err != nil {
		return nil, fail(contracts.ReleaseErrNoSnapshot)
	}
	f, err := os.Open(p)
	if err != nil {
		return nil, fail(contracts.ReleaseErrNoSnapshot)
	}
	// First pass: the file must be what was written.
	h := sha256.New()
	n, err := io.Copy(h, &ctxReader{ctx: ctx, r: f})
	if err != nil {
		_ = f.Close()
		if ctx.Err() != nil {
			return nil, fail(contracts.BackupErrInterrupted)
		}
		return nil, fail(contracts.ReleaseErrNoSnapshot)
	}
	if n != row.Bytes.Int64 || hexs(h.Sum(nil)) != row.Sha256.String {
		_ = f.Close()
		return nil, fail(contracts.ReleaseErrSnapshotCorrupt)
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		_ = f.Close()
		return nil, fail(CodeDisk)
	}
	plain, err := backup.DecryptFrom(f, ident)
	if err != nil {
		_ = f.Close()
		var be *backup.Error
		if errors.As(err, &be) && be.Code == contracts.BackupErrKeyMismatch {
			return nil, fail(contracts.ReleaseErrKeyMismatch)
		}
		return nil, fail(contracts.ReleaseErrSnapshotCorrupt)
	}
	return &Opened{
		Info: Info{
			ID: row.ID, DatabaseID: row.DatabaseID, AppID: row.AppID, ProjectID: row.ProjectID,
			Kind: contracts.SnapshotKind(row.Kind), Bytes: row.Bytes.Int64, PlainBytes: row.PlainBytes.Int64, PgMajor: int(row.PgMajor.Int32),
		},
		Reader: &openedReader{Reader: plain, f: f},
	}, nil
}

type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c *ctxReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}
