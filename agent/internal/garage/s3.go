package garage

import (
	"context"
	"errors"
	"net/url"
	"sync/atomic"
	"time"

	"github.com/ashis05/modulo/agent/internal/secrets"
	"github.com/ashis05/modulo/contracts"
	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/cors"
	"github.com/minio/minio-go/v7/pkg/credentials"
)

// Upload is an unfinished multipart upload.
type Upload struct {
	Key       string
	UploadID  string
	Initiated time.Time
}

// S3 is the data-plane calls the crate manager makes with a bucket's browse key.
// The file browser (cratebrowser) handles the rest of the S3 API.
type S3 interface {
	// SetCORS replaces the bucket's CORS rules with one rule for these origins (GET,
	// PUT, HEAD; ETag exposed). The key needs the bucket's owner permission.
	SetCORS(ctx context.Context, bucket string, origins []string) error
	// ListUploads lists the bucket's unfinished multipart uploads.
	ListUploads(ctx context.Context, bucket string) ([]Upload, error)
	AbortUpload(ctx context.Context, bucket, key, uploadID string) error
	// EmptyBucket removes every object (and so every folder marker) and returns how many.
	EmptyBucket(ctx context.Context, bucket string) (int, error)
}

// S3Opener makes an S3 handle for one key.
type S3Opener interface {
	Open(accessKeyID string, secret secrets.Secret) (S3, error)
}

// S3Dialer is the real S3Opener: minio-go against GARAGE_S3_URL, path style, region garage.
type S3Dialer struct{ Endpoint string }

var _ S3Opener = S3Dialer{}

func (d S3Dialer) Open(accessKeyID string, secret secrets.Secret) (S3, error) {
	u, err := url.Parse(d.Endpoint)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return nil, &Error{Op: "S3Open", Kind: KindBadRequest}
	}
	c, err := minio.New(u.Host, &minio.Options{
		Creds:        credentials.NewStaticV4(accessKeyID, secret.Value(), ""),
		Secure:       u.Scheme == "https",
		Region:       contracts.CrateRegion,
		BucketLookup: minio.BucketLookupPath,
	})
	if err != nil {
		return nil, &Error{Op: "S3Open", Kind: KindBadRequest}
	}
	return &s3Client{c: c, core: minio.Core{Client: c}}, nil
}

type s3Client struct {
	c    *minio.Client
	core minio.Core
}

// s3err maps a minio error to a fixed Kind. The response text is dropped.
func s3err(op string, err error) error {
	if err == nil {
		return nil
	}
	e := &Error{Op: op, Kind: KindUnavailable}
	if ctxErr := contextErr(err); ctxErr != nil {
		e.cause = ctxErr
		return e
	}
	r := minio.ToErrorResponse(err)
	e.Status = r.StatusCode
	switch {
	case r.Code == "NoSuchBucket" || r.Code == "NoSuchKey" || r.Code == "NoSuchUpload":
		e.Kind = KindNotFound
	case r.Code == "AccessDenied" || r.Code == "Forbidden" || r.StatusCode == 403:
		e.Kind = KindUnauthorized
	case r.StatusCode >= 400 && r.StatusCode < 500:
		e.Kind = KindBadRequest
	}
	return e
}

func contextErr(err error) error {
	switch {
	case errors.Is(err, context.Canceled):
		return context.Canceled
	case errors.Is(err, context.DeadlineExceeded):
		return context.DeadlineExceeded
	}
	return nil
}

func (s *s3Client) SetCORS(ctx context.Context, bucket string, origins []string) error {
	cfg := cors.NewConfig([]cors.Rule{{
		AllowedOrigin: origins,
		AllowedMethod: []string{"GET", "PUT", "HEAD"},
		AllowedHeader: []string{"*"},
		ExposeHeader:  []string{"ETag"},
		MaxAgeSeconds: 3600,
	}})
	return s3err("PutBucketCors", s.c.SetBucketCors(ctx, bucket, cfg))
}

func (s *s3Client) ListUploads(ctx context.Context, bucket string) ([]Upload, error) {
	var out []Upload
	for u := range s.c.ListIncompleteUploads(ctx, bucket, "", true) {
		if u.Err != nil {
			return nil, s3err("ListMultipartUploads", u.Err)
		}
		out = append(out, Upload{Key: u.Key, UploadID: u.UploadID, Initiated: u.Initiated})
	}
	return out, nil
}

func (s *s3Client) AbortUpload(ctx context.Context, bucket, key, uploadID string) error {
	return s3err("AbortMultipartUpload", s.core.AbortMultipartUpload(ctx, bucket, key, uploadID))
}

func (s *s3Client) EmptyBucket(ctx context.Context, bucket string) (int, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	keys := make(chan minio.ObjectInfo)
	var listErr error
	var sent atomic.Int64
	go func() {
		defer close(keys)
		for o := range s.c.ListObjects(ctx, bucket, minio.ListObjectsOptions{Recursive: true}) {
			if o.Err != nil {
				listErr = o.Err
				return
			}
			select {
			case keys <- minio.ObjectInfo{Key: o.Key}:
				sent.Add(1)
			case <-ctx.Done():
				return
			}
		}
	}()
	for r := range s.c.RemoveObjects(ctx, bucket, keys, minio.RemoveObjectsOptions{}) {
		if r.Err != nil {
			cancel()
			for range keys { // let the lister finish
			}
			return int(sent.Load()), s3err("DeleteObjects", r.Err)
		}
	}
	if listErr != nil {
		return int(sent.Load()), s3err("ListObjects", listErr)
	}
	// RemoveObjects only reports failures; count what is gone by listing nothing left.
	left := 0
	for o := range s.c.ListObjects(ctx, bucket, minio.ListObjectsOptions{Recursive: true, MaxKeys: 1}) {
		if o.Err != nil {
			return int(sent.Load()), s3err("ListObjects", o.Err)
		}
		left++
		break
	}
	if left > 0 {
		return int(sent.Load()), &Error{Op: "DeleteObjects", Kind: KindUnavailable}
	}
	return int(sent.Load()), nil
}
