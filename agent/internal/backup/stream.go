package backup

import (
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"hash"
	"io"
	"log/slog"
	"time"

	"filippo.io/age"
	"github.com/ashis05/modulo/contracts"
)

// DefaultMaxBytes is the ceiling on the ciphertext of one backup (20 GiB). Past
// it the run ends with "too_large" and nothing is stored.
const DefaultMaxBytes int64 = 20 << 30

// ObjectStore is what Stream needs from a bucket. *Store implements it; tests
// use a fake.
type ObjectStore interface {
	Put(ctx context.Context, key string, r io.Reader, meta map[string]string) (int64, error)
	Stat(ctx context.Context, key string) (int64, error)
	Delete(ctx context.Context, key string) error
	AbortIncomplete(ctx context.Context, key string) error
}

// Producer writes the plaintext of one backup to w and returns when it is done.
// It must stop when ctx is cancelled (kill the helper container, close the
// reader): Stream waits for it, so a source that ignores ctx holds the run. A
// returned error should be a fixed-code *Error where it can be (dump_failed,
// rls_forced); anything else is reported as "internal".
type Producer func(ctx context.Context, w io.Writer) error

// FromReader turns a reader into a Producer. When the reader is also an
// io.Closer it is closed on cancel, so a read blocked on it returns.
func FromReader(r io.Reader) Producer {
	return func(ctx context.Context, w io.Writer) error {
		if c, ok := r.(io.Closer); ok {
			stop := context.AfterFunc(ctx, func() { _ = c.Close() })
			defer stop()
		}
		_, err := io.Copy(w, ctxReader{ctx: ctx, r: r})
		return err
	}
}

type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c ctxReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}

// StreamOptions describes one backup upload.
type StreamOptions struct {
	// Key is the object key. Meta becomes the object's user metadata.
	Key  string
	Meta map[string]string
	// Recipient is who the backup is encrypted to.
	Recipient age.Recipient
	// Gzip compresses the source before encryption (level 6). Leave it off when
	// the source already is gzip (pg_dump --compress).
	Gzip bool
	// MaxBytes caps the ciphertext; 0 means DefaultMaxBytes.
	MaxBytes int64
	// Log gets one line when the stream ends: a code and sizes, never a key.
	Log *slog.Logger
}

// StreamResult is what a finished upload recorded.
type StreamResult struct {
	SrcBytes    int64  // bytes the source produced (before gzip)
	CipherBytes int64  // bytes of the stored object
	SHA256      string // hex sha256 of the stored object (the ciphertext)
}

// Stream is the one backup pipe, shared by every kind of backup:
//
//	src -> [gzip] -> age -> counting + sha256 + size cap -> io.Pipe -> S3 multipart Put (size -1)
//
// Nothing touches the disk; memory is the gzip window, one 64 KiB age chunk and
// the multipart part buffers. It returns only when the source goroutine has
// finished, so nothing is left running. On any failure no object is stored: the
// reader sees an error so the upload is not completed, any unfinished multipart
// upload is aborted with a fresh context (a cancelled one cannot abort), and an
// object whose stored size does not match the count is deleted. Errors are
// fixed codes (see CodeOf).
func Stream(ctx context.Context, store ObjectStore, opt StreamOptions, src Producer) (res StreamResult, err error) {
	maxBytes := opt.MaxBytes
	if maxBytes <= 0 {
		maxBytes = DefaultMaxBytes
	}
	defer func() {
		if err != nil {
			bg, stop := context.WithTimeout(context.WithoutCancel(ctx), 20*time.Second)
			_ = store.AbortIncomplete(bg, opt.Key)
			stop()
		}
		if opt.Log != nil {
			opt.Log.Info("backup stream finished", "ok", err == nil, "code", CodeOf(err),
				"src_bytes", res.SrcBytes, "cipher_bytes", res.CipherBytes)
		}
	}()

	pctx, cancel := context.WithCancel(ctx)
	defer cancel()
	pr, pw := io.Pipe()
	sink := &sinkWriter{w: pw, max: maxBytes, h: sha256.New()}

	type produced struct {
		err error
		src int64
	}
	done := make(chan produced, 1)
	go func() {
		var out produced
		defer func() {
			if r := recover(); r != nil {
				out.err = fail(contracts.BackupErrInternal) // the panic value is not kept: it could carry anything
			}
			_ = pw.CloseWithError(out.err) // nil means a clean end of stream
			done <- out
		}()
		out.err = produce(pctx, sink, opt, src, &out.src)
	}()

	size, putErr := store.Put(pctx, opt.Key, pr, opt.Meta)
	if putErr != nil {
		_ = pr.CloseWithError(putErr) // frees a producer blocked on the pipe
		cancel()                      // and tells the source to stop
	} else {
		_ = pr.Close()
	}
	out := <-done
	res.SrcBytes = out.src

	switch {
	case ctx.Err() != nil:
		if putErr == nil { // the upload finished as the cancel arrived: do not keep a result nobody recorded
			bg, stop := context.WithTimeout(context.WithoutCancel(ctx), 20*time.Second)
			_ = store.Delete(bg, opt.Key)
			stop()
		}
		return res, mapErr(ctx, errors.New("cancelled"), contracts.BackupErrInternal)
	case sink.limitHit:
		return res, fail(contracts.BackupErrTooLarge)
	case out.err != nil && sink.writeErr == nil:
		return res, out.err // the source itself failed
	case putErr != nil:
		return res, mapErr(ctx, putErr, contracts.BackupErrUploadFailed)
	case out.err != nil:
		return res, fail(contracts.BackupErrInternal)
	}
	res.CipherBytes = sink.n
	res.SHA256 = hex.EncodeToString(sink.h.Sum(nil))
	// The stored object must be exactly what was counted.
	stored, serr := store.Stat(ctx, opt.Key)
	if size != sink.n || serr != nil || stored != sink.n {
		bg, stop := context.WithTimeout(context.WithoutCancel(ctx), 20*time.Second)
		_ = store.Delete(bg, opt.Key)
		stop()
		if serr != nil && ctx.Err() != nil {
			return res, mapErr(ctx, serr, contracts.BackupErrUploadFailed)
		}
		return res, fail(contracts.BackupErrUploadFailed)
	}
	return res, nil
}

// produce runs the source through gzip and age into the sink and finishes the
// stream. It does not close the pipe: the caller does, with its error.
func produce(ctx context.Context, sink *sinkWriter, opt StreamOptions, src Producer, srcBytes *int64) error {
	enc, err := EncryptTo(sink, opt.Recipient)
	if err != nil {
		return err
	}
	var top io.Writer = enc
	var gz *gzip.Writer
	if opt.Gzip {
		if gz, err = gzip.NewWriterLevel(enc, 6); err != nil {
			return fail(contracts.BackupErrInternal)
		}
		top = gz
	}
	cw := &countWriter{w: top}
	err = src(ctx, cw)
	*srcBytes = cw.n
	if err == nil {
		err = ctx.Err() // cancelled while the source was finishing: never complete a cut-short stream
	}
	if err == nil && gz != nil {
		err = gz.Close()
	}
	if err == nil {
		err = enc.Close()
	}
	return err
}

type countWriter struct {
	w io.Writer
	n int64
}

func (c *countWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.n += int64(n)
	return n, err
}

// sinkWriter is the last stage: it counts and hashes the ciphertext, enforces
// the size cap and feeds the pipe. Only the producer goroutine writes to it.
type sinkWriter struct {
	w        *io.PipeWriter
	max      int64
	h        hash.Hash
	n        int64
	limitHit bool
	writeErr error // the pipe refused a write: the upload side failed
}

func (s *sinkWriter) Write(p []byte) (int, error) {
	if s.n+int64(len(p)) > s.max {
		s.limitHit = true
		return 0, fail(contracts.BackupErrTooLarge)
	}
	n, err := s.w.Write(p)
	_, _ = s.h.Write(p[:n])
	s.n += int64(n)
	if err != nil {
		s.writeErr = err
	}
	return n, err
}
