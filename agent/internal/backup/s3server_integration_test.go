//go:build integration

package backup

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
)

// A local S3-compatible server for the backup tests: MinIO in a container named
// test-s3-<random>, pinned by digest, bound to 127.0.0.1 only, serving TLS with a
// throwaway certificate (the S3 wrapper refuses plain http, as in production).
// Every container made here is removed when the test ends. The tests skip, with
// a message, when Docker or the image is not available.
//
// The image is MinIO's community build by Chainguard. MinIO the server project
// is in maintenance mode; that is fine for a test fixture.
const s3Image = "chainguard/minio@sha256:bd92a45b821c0d85772c607ed7b49693efe78b3ffffae301b5d1b0981660de22"

type s3Server struct {
	Endpoint  string // https://127.0.0.1:<port>
	Host      string // 127.0.0.1:<port>
	AccessKey string
	SecretKey string
	Roots     *x509.CertPool
	Name      string // container name
}

func docker(ctx context.Context, args ...string) (string, error) {
	out, err := exec.CommandContext(ctx, "docker", args...).CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

// startS3 starts the server and a fresh bucket, or skips the test.
func startS3(t *testing.T, bucket string) *s3Server {
	t.Helper()
	if _, err := exec.LookPath("docker"); err != nil {
		t.Skip("docker is not installed: the S3 tests need a local MinIO container")
	}
	ctx := context.Background()
	if out, err := docker(ctx, "info", "--format", "{{.ServerVersion}}"); err != nil {
		t.Skipf("docker daemon not reachable (%s): the S3 tests need a local MinIO container", out)
	}
	if _, err := docker(ctx, "image", "inspect", s3Image); err != nil {
		pctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
		defer cancel()
		if out, err := docker(pctx, "pull", s3Image); err != nil {
			t.Skipf("cannot pull %s (%s): the S3 tests need it", s3Image, out)
		}
	}

	dir := t.TempDir()
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	roots := writeCert(t, dir)

	var rnd [4]byte
	_, _ = rand.Read(rnd[:])
	s := &s3Server{
		Name:      "test-s3-" + hex.EncodeToString(rnd[:]),
		AccessKey: "p9access" + hex.EncodeToString(rnd[:]),
		SecretKey: "p9secret" + hex.EncodeToString(rnd[:]) + "0123456789",
		Roots:     roots,
	}
	t.Cleanup(func() {
		c, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_, _ = docker(c, "rm", "-f", s.Name)
	})
	out, err := docker(ctx, "run", "-d", "--rm", "--name", s.Name, "--label", "modulo.test=1",
		"--memory", "512m", "--cpus", "1", "--cap-drop", "ALL", "--security-opt", "no-new-privileges:true",
		"--read-only", "--tmpfs", "/data:uid=65532,gid=65532,mode=0700", "--tmpfs", "/tmp",
		"-e", "MINIO_ROOT_USER="+s.AccessKey, "-e", "MINIO_ROOT_PASSWORD="+s.SecretKey,
		"-v", dir+":/certs:ro", "-p", "127.0.0.1::9000",
		s3Image, "server", "/data", "--certs-dir", "/certs", "--address", ":9000")
	if err != nil {
		t.Skipf("cannot start the MinIO container: %s", out)
	}
	port, err := docker(ctx, "port", s.Name, "9000/tcp")
	if err != nil {
		t.Fatalf("docker port: %s", port)
	}
	// "127.0.0.1:49153" (and maybe an IPv6 line)
	line := strings.Split(port, "\n")[0]
	s.Host = line
	if !strings.HasPrefix(s.Host, "127.0.0.1:") {
		t.Fatalf("server is not bound to loopback: %q", s.Host)
	}
	s.Endpoint = "https://" + s.Host

	admin, err := minio.New(s.Host, &minio.Options{
		Creds: credentials.NewStaticV4(s.AccessKey, s.SecretKey, ""), Secure: true,
		Transport: tlsTransport(roots, true),
	})
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(45 * time.Second)
	for {
		mctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		err = admin.MakeBucket(mctx, bucket, minio.MakeBucketOptions{Region: "auto"})
		cancel()
		if err == nil {
			break
		}
		if time.Now().After(deadline) {
			logs, _ := docker(ctx, "logs", "--tail", "20", s.Name)
			t.Fatalf("MinIO did not become ready: %v\n%s", err, logs)
		}
		time.Sleep(500 * time.Millisecond)
	}
	return s
}

// store opens a Store on the test bucket with the root credentials.
func (s *s3Server) store(t *testing.T, bucket string) *Store {
	t.Helper()
	st, err := NewStore(S3Config{Endpoint: s.Endpoint, Region: "auto", Bucket: bucket,
		AccessKeyID: s.AccessKey, SecretAccessKey: s.SecretKey, RootCAs: s.Roots, AllowPrivate: true})
	if err != nil {
		t.Fatal(err)
	}
	return st
}

// writeCert makes a self-signed certificate for 127.0.0.1 in dir (public.crt and
// private.key, the names MinIO looks for) and returns a pool that trusts it.
func writeCert(t *testing.T, dir string) *x509.CertPool {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	serial, _ := rand.Int(rand.Reader, big.NewInt(1<<62))
	tpl := &x509.Certificate{
		SerialNumber: serial, Subject: pkix.Name{CommonName: "test-s3"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses: []net.IP{net.ParseIP("127.0.0.1")}, DNSNames: []string{"localhost"},
		IsCA: true, BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	kb, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	crt := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	if err := os.WriteFile(filepath.Join(dir, "public.crt"), crt, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "private.key"), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: kb}), 0o644); err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(crt)
	return pool
}

func (s *s3Server) String() string { return fmt.Sprintf("s3server(%s)", s.Name) }
