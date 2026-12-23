package dbdump

import (
	"context"
	"errors"
	"fmt"

	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/agent/internal/secrets"
	"github.com/ashis05/modulo/contracts"
	"github.com/google/uuid"
)

// chunkStore is what the chunker needs from the database (*db.Queries).
type chunkStore interface {
	InsertDbDumpChunk(ctx context.Context, arg db.InsertDbDumpChunkParams) error
}

// errTooLarge means the dump passed the size limit. The writer stops, the helper
// is killed and the chunks are deleted.
var errTooLarge = errors.New("dump is over the size limit")

// chunker is the io.Writer the helper's stdout goes to: it cuts the stream into
// contracts.DumpChunkBytes pieces, seals each to the panel's public key and stores
// it. Insert blocks the stream, which is the flow control. The plain bytes live
// only in buf; the sealed copy only in the insert's argument.
type chunker struct {
	ctx    context.Context
	q      chunkStore
	dumpID uuid.UUID
	pub    *[32]byte
	max    int64

	buf    []byte
	seq    int
	chunks int
	total  int64
}

func (c *chunker) Write(p []byte) (int, error) {
	n := len(p)
	if c.total+int64(n) > c.max {
		return 0, errTooLarge
	}
	c.total += int64(n)
	for len(p) > 0 {
		room := contracts.DumpChunkBytes - len(c.buf)
		take := min(room, len(p))
		c.buf = append(c.buf, p[:take]...)
		p = p[take:]
		if len(c.buf) == contracts.DumpChunkBytes {
			if err := c.flush(); err != nil {
				return 0, err
			}
		}
	}
	return n, nil
}

// flush seals and stores whatever is buffered (a no-op when empty).
func (c *chunker) flush() error {
	if len(c.buf) == 0 {
		return nil
	}
	sealed, err := secrets.Seal(c.pub[:], c.buf)
	// The plain bytes are not needed again.
	clear(c.buf)
	c.buf = c.buf[:0]
	if err != nil {
		return errors.New("seal dump chunk failed")
	}
	if err := c.q.InsertDbDumpChunk(c.ctx, db.InsertDbDumpChunkParams{DumpID: c.dumpID, Seq: int32(c.seq), SealedBody: sealed}); err != nil {
		return fmt.Errorf("store dump chunk: %w", sqlErrText(err))
	}
	c.seq++
	c.chunks++
	return nil
}

// sqlErrText drops the driver's message (it can echo parameters).
func sqlErrText(error) error { return errors.New("insert failed") }
