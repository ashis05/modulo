package dbdump

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"testing"

	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/contracts"
	"github.com/google/uuid"
	"golang.org/x/crypto/nacl/box"
)

type memStore struct {
	rows [][]byte
	fail bool
}

func (m *memStore) InsertDbDumpChunk(_ context.Context, a db.InsertDbDumpChunkParams) error {
	if m.fail {
		return errors.New("SECRET driver text with parameters")
	}
	if int(a.Seq) != len(m.rows) {
		return errors.New("out of order")
	}
	m.rows = append(m.rows, a.SealedBody)
	return nil
}

func TestChunkerCutsSealsAndKeepsOrder(t *testing.T) {
	pub, prv, _ := box.GenerateKey(rand.Reader)
	st := &memStore{}
	w := &chunker{ctx: context.Background(), q: st, dumpID: uuid.New(), pub: pub, max: 10 << 20}
	src := make([]byte, 2*contracts.DumpChunkBytes+12345)
	_, _ = rand.Read(src)
	canary := []byte("CANARY-PLAINTEXT-0123456789")
	copy(src[100:], canary)
	// Awkward write sizes, including ones that straddle a chunk boundary.
	for off := 0; off < len(src); {
		n := min(300_000, len(src)-off)
		if got, err := w.Write(src[off : off+n]); err != nil || got != n {
			t.Fatal(got, err)
		}
		off += n
	}
	if err := w.flush(); err != nil {
		t.Fatal(err)
	}
	if w.chunks != 3 || w.total != int64(len(src)) || len(st.rows) != 3 {
		t.Fatalf("chunks %d total %d rows %d", w.chunks, w.total, len(st.rows))
	}
	var back []byte
	for i, r := range st.rows {
		if bytes.Contains(r, canary) {
			t.Fatal("a stored chunk holds plaintext")
		}
		plain, ok := box.OpenAnonymous(nil, r, pub, prv)
		if !ok {
			t.Fatalf("chunk %d does not open with the panel's key", i)
		}
		if i < 2 && len(plain) != contracts.DumpChunkBytes {
			t.Fatalf("chunk %d is %d bytes", i, len(plain))
		}
		back = append(back, plain...)
	}
	if !bytes.Equal(back, src) {
		t.Fatal("the chunks do not rebuild the stream")
	}
}

func TestChunkerStopsAtTheLimit(t *testing.T) {
	pub, _, _ := box.GenerateKey(rand.Reader)
	st := &memStore{}
	w := &chunker{ctx: context.Background(), q: st, dumpID: uuid.New(), pub: pub, max: 1000}
	if _, err := w.Write(make([]byte, 1000)); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte{1}); !errors.Is(err, errTooLarge) {
		t.Fatalf("want errTooLarge, got %v", err)
	}
}

func TestChunkerErrorsCarryNoDriverText(t *testing.T) {
	pub, _, _ := box.GenerateKey(rand.Reader)
	w := &chunker{ctx: context.Background(), q: &memStore{fail: true}, dumpID: uuid.New(), pub: pub, max: 10 << 20}
	_, err := w.Write(make([]byte, contracts.DumpChunkBytes))
	if err == nil {
		t.Fatal("want an error")
	}
	if bytes.Contains([]byte(err.Error()), []byte("SECRET")) {
		t.Fatalf("error leaks driver text: %v", err)
	}
}
