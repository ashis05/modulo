package backup

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"log/slog"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ashis05/modulo/contracts"
)

// fakeStore is an in-memory ObjectStore with the S3 rule that matters: an object
// exists only if the reader ended cleanly.
type fakeStore struct {
	mu        sync.Mutex
	objs      map[string][]byte
	meta      map[string]map[string]string
	aborts    []string
	deletes   []string
	failAfter int64 // Put fails after reading this many bytes (0 = never)
	statLies  bool
}

func newFakeStore() *fakeStore {
	return &fakeStore{objs: map[string][]byte{}, meta: map[string]map[string]string{}}
}

func (f *fakeStore) Put(ctx context.Context, key string, r io.Reader, meta map[string]string) (int64, error) {
	var buf bytes.Buffer
	chunk := make([]byte, 32<<10)
	for {
		n, err := r.Read(chunk)
		buf.Write(chunk[:n])
		if f.failAfter > 0 && int64(buf.Len()) >= f.failAfter {
			return 0, errors.New("the server said: access key AKIA-LEAK-CANARY is bad")
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return 0, err
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.objs[key] = buf.Bytes()
	f.meta[key] = meta
	return int64(buf.Len()), nil
}

func (f *fakeStore) Stat(_ context.Context, key string) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	b, ok := f.objs[key]
	if !ok {
		return 0, ErrNotFound
	}
	if f.statLies {
		return int64(len(b)) + 1, nil
	}
	return int64(len(b)), nil
}

func (f *fakeStore) Delete(_ context.Context, key string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deletes = append(f.deletes, key)
	delete(f.objs, key)
	return nil
}

func (f *fakeStore) AbortIncomplete(_ context.Context, key string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.aborts = append(f.aborts, key)
	return nil
}

func (f *fakeStore) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.objs)
}

func randBytes(n int) []byte {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return b
}

func TestStreamRoundTrip(t *testing.T) {
	for _, gz := range []bool{false, true} {
		id := newKey(t)
		fs := newFakeStore()
		plain := append(randBytes(3<<20), bytes.Repeat([]byte("compressible "), 100000)...)
		res, err := Stream(context.Background(), fs, StreamOptions{
			Key: "k", Meta: map[string]string{"modulo-kind": "daily"}, Recipient: id.Recipient(), Gzip: gz,
		}, FromReader(bytes.NewReader(plain)))
		if err != nil {
			t.Fatalf("gzip=%v: %v", gz, err)
		}
		ct := fs.objs["k"]
		sum := sha256.Sum256(ct)
		if res.SHA256 != hex.EncodeToString(sum[:]) || res.CipherBytes != int64(len(ct)) || res.SrcBytes != int64(len(plain)) {
			t.Fatalf("gzip=%v: result %+v does not match the stored object (%d bytes)", gz, res, len(ct))
		}
		if fs.meta["k"]["modulo-kind"] != "daily" {
			t.Fatal("metadata not passed")
		}
		dr, err := DecryptFrom(bytes.NewReader(ct), id)
		if err != nil {
			t.Fatal(err)
		}
		if gz {
			if dr, err = gzip.NewReader(dr); err != nil {
				t.Fatal(err)
			}
		}
		got, err := io.ReadAll(dr)
		if err != nil || !bytes.Equal(got, plain) {
			t.Fatalf("gzip=%v: plaintext differs (err %v)", gz, err)
		}
		// The wrong key fails with a fixed code.
		if _, err := DecryptFrom(bytes.NewReader(ct), newKey(t)); CodeOf(err) != contracts.BackupErrKeyMismatch {
			t.Fatalf("wrong key: code %q", CodeOf(err))
		}
	}
}

func TestStreamSourceFailureStoresNothing(t *testing.T) {
	fs := newFakeStore()
	id := newKey(t)
	_, err := Stream(context.Background(), fs, StreamOptions{Key: "k", Recipient: id.Recipient()},
		func(_ context.Context, w io.Writer) error {
			_, _ = w.Write(randBytes(1 << 20))
			return fail(contracts.BackupErrDumpFailed)
		})
	if CodeOf(err) != contracts.BackupErrDumpFailed {
		t.Fatalf("code %q, want dump_failed", CodeOf(err))
	}
	if fs.count() != 0 {
		t.Fatal("an object exists after a failed source")
	}
	if len(fs.aborts) != 1 {
		t.Fatalf("incomplete uploads swept %d times, want 1", len(fs.aborts))
	}
}

func TestStreamPutFailureStopsSource(t *testing.T) {
	fs := newFakeStore()
	fs.failAfter = 100 << 10
	id := newKey(t)
	stopped := make(chan struct{})
	_, err := Stream(context.Background(), fs, StreamOptions{Key: "k", Recipient: id.Recipient()},
		func(ctx context.Context, w io.Writer) error {
			defer close(stopped)
			chunk := randBytes(64 << 10)
			for ctx.Err() == nil {
				if _, err := w.Write(chunk); err != nil {
					return err
				}
			}
			return ctx.Err()
		})
	if CodeOf(err) != contracts.BackupErrUploadFailed {
		t.Fatalf("code %q, want upload_failed", CodeOf(err))
	}
	if strings.Contains(err.Error(), "AKIA") {
		t.Fatal("the store's error text reached the caller")
	}
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("the source was not stopped")
	}
	if fs.count() != 0 {
		t.Fatal("object stored")
	}
}

func TestStreamTooLarge(t *testing.T) {
	fs := newFakeStore()
	id := newKey(t)
	_, err := Stream(context.Background(), fs, StreamOptions{Key: "k", Recipient: id.Recipient(), MaxBytes: 50_000},
		FromReader(bytes.NewReader(randBytes(1<<20))))
	if CodeOf(err) != contracts.BackupErrTooLarge {
		t.Fatalf("code %q, want too_large", CodeOf(err))
	}
	if fs.count() != 0 {
		t.Fatal("object stored")
	}
}

func TestStreamSizeMismatchDeletes(t *testing.T) {
	fs := newFakeStore()
	fs.statLies = true
	id := newKey(t)
	_, err := Stream(context.Background(), fs, StreamOptions{Key: "k", Recipient: id.Recipient()},
		FromReader(strings.NewReader("hello")))
	if CodeOf(err) != contracts.BackupErrUploadFailed || fs.count() != 0 {
		t.Fatalf("code %q, objects %d: a size mismatch must fail and delete", CodeOf(err), fs.count())
	}
}

func TestStreamCancelAndDeadline(t *testing.T) {
	settle := func(before int) {
		t.Helper()
		deadline := time.Now().Add(3 * time.Second)
		for runtime.NumGoroutine() > before && time.Now().Before(deadline) {
			time.Sleep(10 * time.Millisecond)
		}
		if n := runtime.NumGoroutine(); n > before {
			buf := make([]byte, 1<<16)
			t.Fatalf("goroutines %d -> %d after the stream ended:\n%s", before, n, buf[:runtime.Stack(buf, true)])
		}
	}
	block := func(ctx context.Context, w io.Writer) error {
		_, _ = w.Write(randBytes(200 << 10))
		<-ctx.Done() // a source that waits for its helper
		return ctx.Err()
	}
	cases := []struct {
		name string
		ctx  func() (context.Context, context.CancelFunc)
		code string
	}{
		{"cancel", func() (context.Context, context.CancelFunc) {
			c, cancel := context.WithCancel(context.Background())
			time.AfterFunc(100*time.Millisecond, cancel)
			return c, cancel
		}, contracts.BackupErrInterrupted},
		{"deadline", func() (context.Context, context.CancelFunc) {
			return context.WithTimeout(context.Background(), 100*time.Millisecond)
		}, contracts.BackupErrTimeout},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			before := runtime.NumGoroutine()
			ctx, cancel := c.ctx()
			defer cancel()
			fs := newFakeStore()
			_, err := Stream(ctx, fs, StreamOptions{Key: "k", Recipient: newKey(t).Recipient()}, block)
			if CodeOf(err) != c.code {
				t.Fatalf("code %q, want %s", CodeOf(err), c.code)
			}
			if fs.count() != 0 || len(fs.aborts) != 1 {
				t.Fatalf("objects %d, sweeps %d", fs.count(), len(fs.aborts))
			}
			settle(before)
		})
	}
	t.Run("a source that ignores the cancel and returns nil never completes", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		fs := newFakeStore()
		_, err := Stream(ctx, fs, StreamOptions{Key: "k", Recipient: newKey(t).Recipient()},
			func(_ context.Context, w io.Writer) error {
				_, _ = w.Write([]byte("partial"))
				cancel()
				return nil
			})
		if err == nil || fs.count() != 0 {
			t.Fatalf("err %v, objects %d: a cut-short stream was completed", err, fs.count())
		}
	})
	t.Run("a reader that is a Closer is closed on cancel", func(t *testing.T) {
		pr, pw := io.Pipe()
		defer pw.Close()
		ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
		defer cancel()
		fs := newFakeStore()
		_, err := Stream(ctx, fs, StreamOptions{Key: "k", Recipient: newKey(t).Recipient()}, FromReader(pr))
		if CodeOf(err) != contracts.BackupErrTimeout {
			t.Fatalf("code %q", CodeOf(err))
		}
	})
}

func TestGateOneAtATime(t *testing.T) {
	g := NewGate(1)
	var mu sync.Mutex
	running, maxRunning := 0, 0
	var wg sync.WaitGroup
	for range 6 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			release, err := g.Acquire(context.Background())
			if err != nil {
				t.Error(err)
				return
			}
			mu.Lock()
			running++
			maxRunning = max(maxRunning, running)
			mu.Unlock()
			time.Sleep(15 * time.Millisecond)
			mu.Lock()
			running--
			mu.Unlock()
			release()
			release() // twice is fine
		}()
	}
	wg.Wait()
	if maxRunning != 1 {
		t.Fatalf("%d ran at once", maxRunning)
	}
	hold, _ := g.Acquire(context.Background())
	defer hold()
	if _, err := g.AcquireWithin(context.Background(), 20*time.Millisecond); CodeOf(err) != contracts.BackupErrBusy {
		t.Fatalf("code %q, want busy", CodeOf(err))
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := g.Acquire(ctx); CodeOf(err) != contracts.BackupErrInterrupted {
		t.Fatalf("code %q, want interrupted", CodeOf(err))
	}
}

// A stream's log line carries a code and sizes, nothing else. The canaries
// stand for an access key in a store's error body, a secret in a source's error
// text, a private key and the object key.
func TestStreamLogsCarryNoSecrets(t *testing.T) {
	var logs bytes.Buffer
	log := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	id := newKey(t)
	const objKey = "prefix/secret-project/secret-db/daily/OBJKEY-CANARY.sql.gz.age"

	fs := newFakeStore()
	fs.failAfter = 10 << 10
	_, _ = Stream(context.Background(), fs, StreamOptions{Key: objKey, Recipient: id.Recipient(), Log: log},
		FromReader(bytes.NewReader(randBytes(1<<20))))
	_, _ = Stream(context.Background(), newFakeStore(), StreamOptions{Key: objKey, Recipient: id.Recipient(), Log: log},
		func(context.Context, io.Writer) error {
			return errors.New("dump said: PGPASSWORD=SRC-SECRET-CANARY " + id.String())
		})
	_, _ = Stream(context.Background(), newFakeStore(), StreamOptions{Key: objKey, Recipient: id.Recipient(), Log: log},
		FromReader(strings.NewReader("fine")))

	out := logs.String()
	for _, leak := range []string{"AKIA", "LEAK-CANARY", "SRC-SECRET-CANARY", "AGE-SECRET-KEY", id.String(), "OBJKEY-CANARY", "secret-project", "secret-db", "PGPASSWORD"} {
		if strings.Contains(out, leak) {
			t.Fatalf("log contains %q:\n%s", leak, out)
		}
	}
	if n := strings.Count(out, "backup stream finished"); n != 3 || !strings.Contains(out, "code=upload_failed") || !strings.Contains(out, "code=internal") {
		t.Fatalf("expected three finish lines with codes:\n%s", out)
	}
}
