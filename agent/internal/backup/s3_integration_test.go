//go:build integration

package backup

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"math/rand/v2"
	"strings"
	"testing"
	"time"

	"github.com/ashis05/modulo/contracts"
)

// The S3 wrapper against a real S3 server (a local MinIO container, see
// s3server_integration_test.go). R2 itself needs a run with a real bucket.

const testBucket = "test-bucket"

// randReader makes n pseudo-random bytes and records their sha256.
type randReader struct {
	left int64
	r    *rand.ChaCha8
	h    interface {
		Write([]byte) (int, error)
		Sum([]byte) []byte
	}
}

func newRandReader(n int64) *randReader {
	var seed [32]byte
	copy(seed[:], "s3-test-seed-0123456789abcdefghi")
	return &randReader{left: n, r: rand.NewChaCha8(seed), h: sha256.New()}
}

func (r *randReader) Read(p []byte) (int, error) {
	if r.left <= 0 {
		return 0, io.EOF
	}
	if int64(len(p)) > r.left {
		p = p[:r.left]
	}
	n, _ := r.r.Read(p)
	r.left -= int64(n)
	_, _ = r.h.Write(p[:n])
	return n, nil
}

func TestS3Store(t *testing.T) {
	srv := startS3(t, testBucket)
	st := srv.store(t, testBucket)
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()

	t.Run("put get stat list delete", func(t *testing.T) {
		data := []byte("hello backups")
		n, err := st.Put(ctx, "modulo/proj/db/daily/a.age", bytes.NewReader(data), map[string]string{"modulo-db": "main"})
		if err != nil || n != int64(len(data)) {
			t.Fatalf("put: %d %v", n, err)
		}
		if sz, err := st.Stat(ctx, "modulo/proj/db/daily/a.age"); err != nil || sz != int64(len(data)) {
			t.Fatalf("stat: %d %v", sz, err)
		}
		rc, err := st.Get(ctx, "modulo/proj/db/daily/a.age")
		if err != nil {
			t.Fatal(err)
		}
		got, _ := io.ReadAll(rc)
		rc.Close()
		if !bytes.Equal(got, data) {
			t.Fatalf("got %q", got)
		}
		_, _ = st.Put(ctx, "modulo/proj/db/weekly/b.age", strings.NewReader("x"), nil)
		_, _ = st.Put(ctx, "other/c.age", strings.NewReader("x"), nil)
		keys, err := st.List(ctx, "modulo/proj/db/", 0)
		if err != nil || len(keys) != 2 {
			t.Fatalf("list: %v %v", keys, err)
		}
		if keys, _ := st.List(ctx, "modulo/", 1); len(keys) != 1 {
			t.Fatalf("list max: %v", keys)
		}
		if err := st.Delete(ctx, "modulo/proj/db/daily/a.age"); err != nil {
			t.Fatal(err)
		}
		if _, err := st.Stat(ctx, "modulo/proj/db/daily/a.age"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("stat after delete: %v", err)
		}
		if _, err := st.Get(ctx, "modulo/proj/db/daily/a.age"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("get after delete: %v", err)
		}
		if err := st.Delete(ctx, "modulo/never-existed"); err != nil {
			t.Fatalf("deleting a missing object must not fail: %v", err)
		}
	})

	t.Run("a multipart upload of unknown size", func(t *testing.T) {
		// 40 MiB over 16 MiB parts: three parts, equal sized except the last.
		const size = 40 << 20
		src := newRandReader(size)
		n, err := st.Put(ctx, "big/obj.age", src, nil)
		if err != nil || n != size {
			t.Fatalf("put: %d %v", n, err)
		}
		if sz, err := st.Stat(ctx, "big/obj.age"); err != nil || sz != size {
			t.Fatalf("stat: %d %v", sz, err)
		}
		rc, err := st.Get(ctx, "big/obj.age")
		if err != nil {
			t.Fatal(err)
		}
		h := sha256.New()
		if _, err := io.Copy(h, rc); err != nil {
			t.Fatal(err)
		}
		rc.Close()
		if !bytes.Equal(h.Sum(nil), src.h.Sum(nil)) {
			t.Fatal("the downloaded object differs from what was uploaded")
		}
		if up, _ := st.ListIncompleteUploads(ctx, "big/"); len(up) != 0 {
			t.Fatalf("incomplete uploads left: %v", up)
		}
	})

	t.Run("a source that fails mid-stream leaves no object and no parts", func(t *testing.T) {
		boom := errors.New("pg_dump died: password=hunter2")
		src := io.MultiReader(io.LimitReader(newRandReader(1<<40), 36<<20), &failReader{err: boom})
		_, err := st.Put(ctx, "abort/obj.age", src, nil)
		if err == nil {
			t.Fatal("want an error")
		}
		if strings.Contains(err.Error(), "hunter2") {
			t.Fatalf("the source's error text leaked: %v", err)
		}
		if _, err := st.Stat(ctx, "abort/obj.age"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("the object exists: %v", err)
		}
		if up, _ := st.ListIncompleteUploads(ctx, "abort/"); len(up) != 0 {
			t.Fatalf("incomplete uploads left: %v", up)
		}
	})

	t.Run("cancelling mid-upload leaves nothing", func(t *testing.T) {
		cctx, stop := context.WithCancel(ctx)
		src := &cancelAfter{r: newRandReader(1 << 40), after: 20 << 20, cancel: stop}
		_, err := st.Put(cctx, "cancel/obj.age", src, nil)
		if CodeOf(err) != contracts.BackupErrInterrupted {
			t.Fatalf("code = %q (%v)", CodeOf(err), err)
		}
		time.Sleep(300 * time.Millisecond)
		if _, err := st.Stat(ctx, "cancel/obj.age"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("the object exists: %v", err)
		}
		if up, _ := st.ListIncompleteUploads(ctx, "cancel/"); len(up) != 0 {
			t.Fatalf("incomplete uploads left: %v", up)
		}
	})

	t.Run("a private address is refused unless a test allows it", func(t *testing.T) {
		// The same local server, reached without AllowPrivate: refused at dial time.
		locked, _ := NewStore(S3Config{Endpoint: srv.Endpoint, Bucket: testBucket, AccessKeyID: srv.AccessKey,
			SecretAccessKey: srv.SecretKey, RootCAs: srv.Roots})
		err := locked.BucketExists(ctx)
		if CodeOf(err) != contracts.BackupErrEndpointUnreachable {
			t.Fatalf("code = %q (%v)", CodeOf(err), err)
		}
	})

	t.Run("error codes", func(t *testing.T) {
		bad, err := NewStore(S3Config{Endpoint: srv.Endpoint, Bucket: testBucket, AccessKeyID: srv.AccessKey,
			SecretAccessKey: "wrong-secret-value-0123456789", RootCAs: srv.Roots, AllowPrivate: true})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := bad.Put(ctx, "k", strings.NewReader("x"), nil); CodeOf(err) != contracts.BackupErrAuthFailed {
			t.Errorf("wrong secret: code %q (%v)", CodeOf(err), err)
		}
		if err := bad.BucketExists(ctx); CodeOf(err) != contracts.BackupErrAuthFailed {
			t.Errorf("wrong secret, bucket check: code %q (%v)", CodeOf(err), err)
		}
		nobucket, _ := NewStore(S3Config{Endpoint: srv.Endpoint, Bucket: "test-no-such-bucket", AccessKeyID: srv.AccessKey,
			SecretAccessKey: srv.SecretKey, RootCAs: srv.Roots, AllowPrivate: true})
		if err := nobucket.BucketExists(ctx); CodeOf(err) != contracts.BackupErrBucketMissing {
			t.Errorf("missing bucket: code %q (%v)", CodeOf(err), err)
		}
		if _, err := nobucket.Put(ctx, "k", strings.NewReader("x"), nil); CodeOf(err) != contracts.BackupErrBucketMissing {
			t.Errorf("put to a missing bucket: code %q (%v)", CodeOf(err), err)
		}
		down, _ := NewStore(S3Config{Endpoint: "https://127.0.0.1:1", Bucket: testBucket, AccessKeyID: "a", SecretAccessKey: "s", AllowPrivate: true})
		if _, err := down.Put(ctx, "k", strings.NewReader("x"), nil); CodeOf(err) != contracts.BackupErrEndpointUnreachable {
			t.Errorf("unreachable: code %q (%v)", CodeOf(err), err)
		}
		if err := down.BucketExists(ctx); CodeOf(err) != contracts.BackupErrEndpointUnreachable {
			t.Errorf("unreachable, bucket check: code %q (%v)", CodeOf(err), err)
		}
		// A certificate the system does not trust is "unreachable", not a crash.
		untrusted, _ := NewStore(S3Config{Endpoint: srv.Endpoint, Bucket: testBucket, AccessKeyID: srv.AccessKey, SecretAccessKey: srv.SecretKey, AllowPrivate: true})
		if err := untrusted.BucketExists(ctx); CodeOf(err) != contracts.BackupErrEndpointUnreachable {
			t.Errorf("untrusted certificate: code %q (%v)", CodeOf(err), err)
		}
		// No error text may carry the endpoint, a key or the secret.
		for _, e := range []error{func() error { _, e := bad.Put(ctx, "k", strings.NewReader("x"), nil); return e }(), down.BucketExists(ctx)} {
			for _, leak := range []string{srv.SecretKey, "wrong-secret", srv.AccessKey, "127.0.0.1", testBucket} {
				if strings.Contains(e.Error(), leak) {
					t.Errorf("error %q leaks %q", e, leak)
				}
			}
		}
	})
}

type failReader struct{ err error }

func (f *failReader) Read([]byte) (int, error) { return 0, f.err }

// cancelAfter cancels a context once `after` bytes have been read.
type cancelAfter struct {
	r      io.Reader
	after  int64
	read   int64
	cancel context.CancelFunc
}

func (c *cancelAfter) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.read += int64(n)
	if c.read >= c.after {
		c.cancel()
	}
	return n, err
}
