package backup

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"syscall"
	"time"

	"github.com/ashis05/modulo/contracts"
	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
)

var (
	contextDeadline = context.DeadlineExceeded
	contextCanceled = context.Canceled
)

// ErrNotFound is returned by Get and Stat for a missing object. It is not a
// failure code: a caller decides what a missing object means.
var ErrNotFound = errors.New("object not found")

// Upload shape: 16 MiB parts, one upload thread, so the peak is
// about two part buffers. R2 needs equal-sized parts except the last; minio-go
// sends equal parts.
const (
	PartSize   = 16 << 20
	NumThreads = 1
)

// S3Config says where and how to reach one bucket.
type S3Config struct {
	// Endpoint is https://host[:port]. Plain http is refused.
	Endpoint string
	Region   string // "auto" for R2
	Bucket   string
	// Access key id and secret. They live in the client for the length of the job.
	AccessKeyID     string
	SecretAccessKey string
	// RootCAs trusts extra certificate authorities. Only tests set it (a local
	// S3 server with a self-signed certificate); production uses the system pool.
	RootCAs *x509.CertPool
	// AllowPrivate lets the client connect to loopback, private and link-local
	// addresses. Only tests set it. In production the endpoint is user input and
	// the agent sits on internal networks, so a name that resolves to one of
	// those is refused at dial time (the check follows DNS, so it cannot be dodged
	// with a host name).
	AllowPrivate bool
	// AllowInsecure accepts a plain http endpoint (a local MinIO from
	// dev/compose.yml or a CI container). Only tests set it.
	AllowInsecure bool
}

// Store is a small S3 client over one bucket: put, get, stat, delete, list.
// minio-go is imported here and nowhere else, so replacing it is one file.
type Store struct {
	c      *minio.Client
	bucket string
}

// NewStore builds the client. It makes no network call. An endpoint that is not
// https, has userinfo, a path or a query is refused (code "not_configured").
func NewStore(cfg S3Config) (*Store, error) {
	u, err := url.Parse(cfg.Endpoint)
	httpOK := cfg.AllowInsecure && err == nil && u.Scheme == "http"
	if err != nil || (u.Scheme != "https" && !httpOK) || u.Host == "" || u.User != nil ||
		(u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
		return nil, fail(contracts.BackupErrNotConfigured)
	}
	if cfg.Bucket == "" || cfg.AccessKeyID == "" || cfg.SecretAccessKey == "" {
		return nil, fail(contracts.BackupErrNotConfigured)
	}
	region := cfg.Region
	if region == "" {
		region = "auto"
	}
	c, err := minio.New(u.Host, &minio.Options{
		Creds:     credentials.NewStaticV4(cfg.AccessKeyID, cfg.SecretAccessKey, ""),
		Secure:    !httpOK,
		Region:    region,
		Transport: tlsTransport(cfg.RootCAs, cfg.AllowPrivate),
	})
	if err != nil {
		return nil, fail(contracts.BackupErrNotConfigured)
	}
	return &Store{c: c, bucket: cfg.Bucket}, nil
}

// Put streams r to key as one object, of unknown length: a multipart upload with
// PartSize parts. meta becomes user metadata. It returns the bytes uploaded. A
// failed or cancelled upload is aborted by the client, so no stray parts stay.
func (s *Store) Put(ctx context.Context, key string, r io.Reader, meta map[string]string) (int64, error) {
	info, err := s.c.PutObject(ctx, s.bucket, key, r, -1, minio.PutObjectOptions{
		ContentType:  "application/octet-stream",
		UserMetadata: meta,
		PartSize:     PartSize,
		NumThreads:   NumThreads,
	})
	if err != nil {
		return 0, mapErr(ctx, err, contracts.BackupErrUploadFailed)
	}
	return info.Size, nil
}

// AbortIncomplete removes any unfinished multipart upload for key. Put aborts
// its own upload on failure, but with a cancelled context that call fails too,
// so the pipeline sweeps here with a fresh context.
func (s *Store) AbortIncomplete(ctx context.Context, key string) error {
	if err := s.c.RemoveIncompleteUpload(ctx, s.bucket, key); err != nil {
		return mapErr(ctx, err, contracts.BackupErrInternal)
	}
	return nil
}

// Get opens key for reading. The caller closes the reader. A missing object is ErrNotFound.
func (s *Store) Get(ctx context.Context, key string) (io.ReadCloser, error) {
	o, err := s.c.GetObject(ctx, s.bucket, key, minio.GetObjectOptions{})
	if err != nil {
		return nil, mapErr(ctx, err, contracts.BackupErrInternal)
	}
	// GetObject is lazy: the first read (or Stat) is where a missing object shows.
	if _, err := o.Stat(); err != nil {
		_ = o.Close()
		return nil, mapErr(ctx, err, contracts.BackupErrInternal)
	}
	return o, nil
}

// Stat returns the stored size of key. A missing object is ErrNotFound.
func (s *Store) Stat(ctx context.Context, key string) (int64, error) {
	st, err := s.c.StatObject(ctx, s.bucket, key, minio.StatObjectOptions{})
	if err != nil {
		return 0, mapErr(ctx, err, contracts.BackupErrInternal)
	}
	return st.Size, nil
}

// Delete removes key. Deleting a missing object is not an error.
func (s *Store) Delete(ctx context.Context, key string) error {
	if err := s.c.RemoveObject(ctx, s.bucket, key, minio.RemoveObjectOptions{}); err != nil {
		if errors.Is(mapErr(ctx, err, contracts.BackupErrInternal), ErrNotFound) {
			return nil
		}
		return mapErr(ctx, err, contracts.BackupErrInternal)
	}
	return nil
}

// List returns the keys under prefix (recursive), at most max (0 = no limit).
func (s *Store) List(ctx context.Context, prefix string, max int) ([]string, error) {
	lctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var keys []string
	for o := range s.c.ListObjects(lctx, s.bucket, minio.ListObjectsOptions{Prefix: prefix, Recursive: true}) {
		if o.Err != nil {
			return nil, mapErr(ctx, o.Err, contracts.BackupErrInternal)
		}
		keys = append(keys, o.Key)
		if max > 0 && len(keys) >= max {
			break
		}
	}
	return keys, nil
}

// ListIncompleteUploads returns the keys of unfinished multipart uploads under
// prefix. Tests use it to prove an aborted upload left nothing behind.
func (s *Store) ListIncompleteUploads(ctx context.Context, prefix string) ([]string, error) {
	lctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var keys []string
	for o := range s.c.ListIncompleteUploads(lctx, s.bucket, prefix, true) {
		if o.Err != nil {
			return nil, mapErr(ctx, o.Err, contracts.BackupErrInternal)
		}
		keys = append(keys, o.Key)
	}
	return keys, nil
}

// BucketExists asks whether the bucket is there and reachable with these credentials.
func (s *Store) BucketExists(ctx context.Context) error {
	ok, err := s.c.BucketExists(ctx, s.bucket)
	if err != nil {
		return mapErr(ctx, err, contracts.BackupErrInternal)
	}
	if !ok {
		return fail(contracts.BackupErrBucketMissing)
	}
	return nil
}

// tlsTransport is the transport NewStore builds, for tests that need a raw client.
func tlsTransport(roots *x509.CertPool, allowPrivate bool) *http.Transport {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	if !allowPrivate {
		d := &net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second, Control: publicOnly}
		tr.DialContext = d.DialContext
	}
	tr.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: roots}
	tr.ResponseHeaderTimeout = 2 * time.Minute
	return tr
}

// cgnat is 100.64.0.0/10 (carrier-grade NAT, which Tailscale also uses).
var cgnat = &net.IPNet{IP: net.IPv4(100, 64, 0, 0), Mask: net.CIDRMask(10, 32)}

// publicOnly is a dialer Control hook: it runs after DNS, with the address about
// to be connected, and refuses anything that is not a public unicast address.
func publicOnly(_, address string, _ syscall.RawConn) error {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return errors.New("refused address")
	}
	ip := net.ParseIP(host)
	if ip == nil || ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() ||
		ip.IsInterfaceLocalMulticast() || ip.IsMulticast() || ip.IsUnspecified() || cgnat.Contains(ip) {
		return errors.New("refused address")
	}
	return nil
}

// mapErr turns whatever the client returned into a fixed code. The client's own
// error text can hold the host, the bucket and a request id, so it is dropped.
// def is the code for an error that is none of the known kinds.
func mapErr(ctx context.Context, err error, def string) error {
	if err == nil {
		return nil
	}
	if ctx.Err() != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return fail(contracts.BackupErrTimeout)
		}
		return fail(contracts.BackupErrInterrupted)
	}
	var be *Error
	if errors.As(err, &be) {
		return be
	}
	resp := minio.ToErrorResponse(err)
	switch resp.Code {
	case "NoSuchKey", "NotFound":
		// StatObject on a missing key has no body, so the code may be "NoSuchKey"
		// or just a 404 status.
		return ErrNotFound
	case "NoSuchBucket":
		return fail(contracts.BackupErrBucketMissing)
	case "AccessDenied", "InvalidAccessKeyId", "SignatureDoesNotMatch", "InvalidToken", "ExpiredToken", "AllAccessDisabled", "AccountProblem":
		return fail(contracts.BackupErrAuthFailed)
	case "RequestTimeout", "RequestTimeTooSkewed":
		return fail(contracts.BackupErrTimeout)
	}
	switch resp.StatusCode {
	case http.StatusNotFound:
		if resp.Code == "" {
			return ErrNotFound
		}
	case http.StatusUnauthorized, http.StatusForbidden:
		return fail(contracts.BackupErrAuthFailed)
	}
	var ne net.Error
	var dnsErr *net.DNSError
	var opErr *net.OpError
	var tlsErr *tls.CertificateVerificationError
	if errors.As(err, &ne) || errors.As(err, &dnsErr) || errors.As(err, &opErr) || errors.As(err, &tlsErr) ||
		errors.Is(err, io.ErrUnexpectedEOF) || strings.Contains(err.Error(), "connection refused") {
		return fail(contracts.BackupErrEndpointUnreachable)
	}
	return fail(def)
}

// ObjectInfo is what a copy check compares: the stored size and ETag.
type ObjectInfo struct {
	Size int64
	ETag string
}

// Head returns the size and ETag of key. A missing object is ErrNotFound.
func (s *Store) Head(ctx context.Context, key string) (ObjectInfo, error) {
	st, err := s.c.StatObject(ctx, s.bucket, key, minio.StatObjectOptions{})
	if err != nil {
		return ObjectInfo{}, mapErr(ctx, err, contracts.BackupErrInternal)
	}
	return ObjectInfo{Size: st.Size, ETag: strings.Trim(st.ETag, `"`)}, nil
}

// Copy copies one object inside the bucket on the server (S3 CopyObject, no
// download), keeping its user metadata. The source is never changed.
func (s *Store) Copy(ctx context.Context, from, to string) error {
	_, err := s.c.CopyObject(ctx,
		minio.CopyDestOptions{Bucket: s.bucket, Object: to},
		minio.CopySrcOptions{Bucket: s.bucket, Object: from})
	if err != nil {
		return mapErr(ctx, err, contracts.BackupErrUploadFailed)
	}
	return nil
}
