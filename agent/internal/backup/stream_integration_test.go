//go:build integration

package backup

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"log/slog"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ashis05/modulo/contracts"
	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
)

// streamStore returns a store on a fresh bucket. It uses the S3 server named by
// TEST_S3_ENDPOINT, TEST_S3_ACCESS_KEY and TEST_S3_SECRET_KEY (make db-up starts
// one on 127.0.0.1:9000; CI starts one too), plain http, loopback. Without
// those variables it starts its own container like the other S3 tests do.
func streamStore(t *testing.T) (*Store, string) {
	t.Helper()
	ep := os.Getenv("TEST_S3_ENDPOINT")
	if ep == "" {
		srv := startS3(t, testBucket)
		return srv.store(t, testBucket), testBucket
	}
	access, secret := os.Getenv("TEST_S3_ACCESS_KEY"), os.Getenv("TEST_S3_SECRET_KEY")
	var rnd [6]byte
	_, _ = rand.Read(rnd[:])
	bucket := "test-" + hex.EncodeToString(rnd[:])
	u, err := url.Parse(ep)
	if err != nil {
		t.Fatal(err)
	}
	admin, err := minio.New(u.Host, &minio.Options{Creds: credentials.NewStaticV4(access, secret, ""), Secure: u.Scheme == "https"})
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(30 * time.Second)
	for {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		err = admin.MakeBucket(ctx, bucket, minio.MakeBucketOptions{})
		cancel()
		if err == nil {
			break
		}
		if time.Now().After(deadline) {
			if os.Getenv("CI") != "" {
				t.Fatalf("TEST_S3_ENDPOINT is set but the server is not reachable: %v", err)
			}
			t.Skip("TEST_S3_ENDPOINT is set but the server is not reachable (make db-up starts it)")
		}
		time.Sleep(500 * time.Millisecond)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		for o := range admin.ListObjects(ctx, bucket, minio.ListObjectsOptions{Recursive: true}) {
			_ = admin.RemoveObject(ctx, bucket, o.Key, minio.RemoveObjectOptions{})
		}
		_ = admin.RemoveIncompleteUpload(ctx, bucket, "")
		_ = admin.RemoveBucket(ctx, bucket)
	})
	st, err := NewStore(S3Config{Endpoint: ep, Region: "auto", Bucket: bucket, AccessKeyID: access, SecretAccessKey: secret,
		AllowPrivate: true, AllowInsecure: u.Scheme == "http"})
	if err != nil {
		t.Fatal(err)
	}
	return st, bucket
}

func readAll(t *testing.T, st *Store, key string) []byte {
	t.Helper()
	rc, err := st.Get(context.Background(), key)
	if err != nil {
		t.Fatal(err)
	}
	defer rc.Close()
	b, err := io.ReadAll(rc)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func sum(b []byte) string { h := sha256.Sum256(b); return hex.EncodeToString(h[:]) }

func TestStreamAgainstS3(t *testing.T) {
	st, _ := streamStore(t)
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	id := newKey(t)

	t.Run("round trip over several parts, Go library and the real age binary", func(t *testing.T) {
		// 40 MiB of random bytes is more than two 16 MiB parts of ciphertext.
		plain := randBytes(40 << 20)
		var logs bytes.Buffer
		res, err := Stream(ctx, st, StreamOptions{
			Key: "rt/obj.age", Meta: map[string]string{"modulo-kind": "daily"}, Recipient: id.Recipient(), Gzip: true,
			Log: slog.New(slog.NewTextHandler(&logs, nil)),
		}, FromReader(bytes.NewReader(plain)))
		if err != nil {
			t.Fatal(err)
		}
		ct := readAll(t, st, "rt/obj.age")
		if res.SHA256 != sum(ct) || res.CipherBytes != int64(len(ct)) || res.SrcBytes != int64(len(plain)) {
			t.Fatalf("result %+v does not match the stored object (%d bytes)", res, len(ct))
		}
		if res.CipherBytes < 2*PartSize {
			t.Fatalf("object is %d bytes: the multipart path was not exercised", res.CipherBytes)
		}
		if n, err := st.Stat(ctx, "rt/obj.age"); err != nil || n != res.CipherBytes {
			t.Fatalf("stat %d %v", n, err)
		}
		dr, err := DecryptFrom(bytes.NewReader(ct), id)
		if err != nil {
			t.Fatal(err)
		}
		gr, err := gzip.NewReader(dr)
		if err != nil {
			t.Fatal(err)
		}
		got, err := io.ReadAll(gr)
		if err != nil || sum(got) != sum(plain) {
			t.Fatalf("Go library: plaintext differs (%v)", err)
		}
		// The wrong key cannot read it.
		if _, err := DecryptFrom(bytes.NewReader(ct), newKey(t)); CodeOf(err) != contracts.BackupErrKeyMismatch {
			t.Fatalf("wrong key: %q", CodeOf(err))
		}
		// The real age binary (the one a person uses on a laptop) reads it too.
		bin, lerr := exec.LookPath("age")
		if lerr != nil {
			if os.Getenv("CI") != "" {
				t.Fatal("age is not installed on CI")
			}
			t.Skip("age binary not installed")
		}
		dir := t.TempDir()
		keyFile := filepath.Join(dir, "k.key")
		if err := os.WriteFile(keyFile, []byte(id.String()+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command(bin, "-d", "-i", keyFile)
		cmd.Stdin = bytes.NewReader(ct)
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("age -d: %v", err)
		}
		gr2, err := gzip.NewReader(bytes.NewReader(out))
		if err != nil {
			t.Fatal(err)
		}
		got2, _ := io.ReadAll(gr2)
		if sum(got2) != sum(plain) {
			t.Fatal("age binary: plaintext differs")
		}
		// And the wrong key makes the binary fail.
		wrong := filepath.Join(dir, "w.key")
		_ = os.WriteFile(wrong, []byte(newKey(t).String()+"\n"), 0o600)
		bad := exec.Command(bin, "-d", "-i", wrong)
		bad.Stdin = bytes.NewReader(ct)
		if _, err := bad.Output(); err == nil {
			t.Fatal("age -d with the wrong key succeeded")
		}
		if strings.Contains(logs.String(), "rt/obj") || strings.Contains(logs.String(), "AGE-SECRET-KEY") {
			t.Fatalf("log leaks: %s", logs.String())
		}
	})

	// A 20 MiB write first, so a multipart upload is already open when it fails.
	big := func(w io.Writer) { _, _ = w.Write(randBytes(20 << 20)) }
	noLeftovers := func(t *testing.T, prefix string) {
		t.Helper()
		keys, err := st.List(ctx, prefix, 0)
		if err != nil || len(keys) != 0 {
			t.Fatalf("objects after a failed stream: %v %v", keys, err)
		}
		inc, err := st.ListIncompleteUploads(ctx, prefix)
		if err != nil || len(inc) != 0 {
			t.Fatalf("stray multipart uploads: %v %v", inc, err)
		}
	}

	t.Run("source failure mid-stream", func(t *testing.T) {
		_, err := Stream(ctx, st, StreamOptions{Key: "src/obj.age", Recipient: id.Recipient()}, func(_ context.Context, w io.Writer) error {
			big(w)
			return fail(contracts.BackupErrDumpFailed)
		})
		if CodeOf(err) != contracts.BackupErrDumpFailed {
			t.Fatalf("code %q", CodeOf(err))
		}
		noLeftovers(t, "src/")
	})

	t.Run("cancel mid-stream leaves no object and no stray parts", func(t *testing.T) {
		cctx, ccancel := context.WithCancel(ctx)
		_, err := Stream(cctx, st, StreamOptions{Key: "cancel/obj.age", Recipient: id.Recipient()}, func(c context.Context, w io.Writer) error {
			big(w)
			ccancel()
			<-c.Done()
			return c.Err()
		})
		ccancel()
		if CodeOf(err) != contracts.BackupErrInterrupted {
			t.Fatalf("code %q", CodeOf(err))
		}
		noLeftovers(t, "cancel/")
	})

	t.Run("deadline mid-stream", func(t *testing.T) {
		dctx, dcancel := context.WithTimeout(ctx, 3*time.Second)
		defer dcancel()
		_, err := Stream(dctx, st, StreamOptions{Key: "dl/obj.age", Recipient: id.Recipient()}, func(c context.Context, w io.Writer) error {
			big(w)
			<-c.Done()
			return c.Err()
		})
		if CodeOf(err) != contracts.BackupErrTimeout {
			t.Fatalf("code %q", CodeOf(err))
		}
		noLeftovers(t, "dl/")
	})

	t.Run("size ceiling", func(t *testing.T) {
		_, err := Stream(ctx, st, StreamOptions{Key: "big/obj.age", Recipient: id.Recipient(), MaxBytes: 18 << 20}, func(_ context.Context, w io.Writer) error {
			for range 4 {
				big(w)
			}
			return nil
		})
		if CodeOf(err) != contracts.BackupErrTooLarge {
			t.Fatalf("code %q", CodeOf(err))
		}
		noLeftovers(t, "big/")
	})

	t.Run("prune through the real store", func(t *testing.T) {
		for _, k := range []string{"pr/a", "pr/b", "pr/c", "pr/outside"} {
			if _, err := st.Put(ctx, k, strings.NewReader("x"), nil); err != nil {
				t.Fatal(err)
			}
		}
		at := time.Now()
		items := []Item{
			{ID: "a", Key: "pr/a", Kind: "daily", Time: at.Add(-3 * time.Hour)},
			{ID: "b", Key: "pr/b", Kind: "daily", Time: at.Add(-2 * time.Hour)},
			{ID: "c", Key: "pr/c", Kind: "daily", Time: at.Add(-time.Hour)},
		}
		res, err := Prune(ctx, st, items, Policy{Daily: 1}, func(context.Context, string, bool) error { return nil })
		if err != nil || len(res.Pruned) != 2 {
			t.Fatalf("%v %v", res, err)
		}
		keys, _ := st.List(ctx, "pr/", 0)
		if strings.Join(keys, ",") != "pr/c,pr/outside" {
			t.Fatalf("left %v: only keys in rows may be deleted", keys)
		}
	})
}
