package cratebrowser

import (
	"context"
	"errors"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/ashis05/modulo/agent/internal/cratemgr"
	"github.com/ashis05/modulo/contracts"
	"github.com/google/uuid"
	"github.com/minio/minio-go/v7"
)

// result is what an operation produced. code is empty on success; a failure with a body
// (needs_confirm carries the count) still seals the body.
type result struct {
	body  *contracts.CrateResultBody
	code  string
	count int
	bytes int64
}

func fail(code string) result { return result{code: code} }

// session is one request's S3 access to one crate.
type session struct {
	h       *Handler
	crateID uuid.UUID
	bucket  string
	c       *minio.Client // talks to Garage (GARAGE_S3_URL) with the crate's browse key
	core    minio.Core
	pre     *minio.Client // offline: only signs URLs for https://s3.<base domain>
	now     func() time.Time
}

// codeOf turns any error into a fixed code. The text of an error is never used.
func codeOf(err error) string {
	if err == nil {
		return ""
	}
	if c := cratemgr.Code(err); c != "" {
		return c
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return contracts.CrateErrTimeout
	}
	r := minio.ToErrorResponse(err)
	switch {
	case r.Code == "NoSuchKey" || r.Code == "NoSuchBucket" || r.Code == "NoSuchUpload" || r.StatusCode == 404:
		return contracts.CrateErrNotFound
	case r.StatusCode == 403:
		return contracts.CrateErrRefused
	case r.Code == "InvalidPart" || r.Code == "InvalidPartOrder" || r.Code == "EntityTooSmall" || r.Code == "InvalidArgument":
		return contracts.CrateErrBadRequest
	case r.StatusCode >= 400 && r.StatusCode < 500 && r.StatusCode != 408 && r.StatusCode != 429:
		return contracts.CrateErrBadRequest
	}
	return contracts.CrateErrGarageUnavailable
}

func pageSize(n int) int {
	if n <= 0 || n > contracts.CratePageSize {
		return contracts.CratePageSize
	}
	return n
}

func entry(o minio.ObjectInfo) contracts.CrateEntry {
	e := contracts.CrateEntry{Key: o.Key, Size: o.Size, ContentType: o.ContentType}
	if !o.LastModified.IsZero() {
		e.LastModified = o.LastModified.UTC().Format(time.RFC3339)
	}
	return e
}

func (s *session) run(ctx context.Context, in contracts.CrateRequestInput) result {
	switch in.Op {
	case contracts.CrateOpList:
		return s.list(ctx, in)
	case contracts.CrateOpHead:
		return s.head(ctx, in)
	case contracts.CrateOpSearch:
		return s.search(ctx, in)
	case contracts.CrateOpDownload, contracts.CrateOpPreview:
		return s.download(ctx, in)
	case contracts.CrateOpMkdir:
		return s.mkdir(ctx, in)
	case contracts.CrateOpDelete:
		return s.del(ctx, in)
	case contracts.CrateOpUpload:
		return s.upload(ctx, in)
	case contracts.CrateOpUploadBegin:
		return s.uploadBegin(ctx, in)
	case contracts.CrateOpUploadPart:
		return s.uploadPart(ctx, in)
	case contracts.CrateOpUploadComplete:
		return s.uploadComplete(ctx, in)
	case contracts.CrateOpUploadAbort:
		return s.uploadAbort(ctx, in)
	}
	return fail(contracts.CrateErrBadRequest)
}

// list: folders (common prefixes) and objects directly under Prefix, one page.
func (s *session) list(_ context.Context, in contracts.CrateRequestInput) result {
	if !validKey(in.Prefix, true) || len(in.Cursor) > 2048 {
		return fail(contracts.CrateErrBadKey)
	}
	res, err := s.core.ListObjectsV2(s.bucket, in.Prefix, "", in.Cursor, "/", pageSize(in.PageSize))
	if err != nil {
		return fail(codeOf(err))
	}
	body := &contracts.CrateResultBody{}
	for _, p := range res.CommonPrefixes {
		body.Folders = append(body.Folders, p.Prefix)
	}
	for _, o := range res.Contents {
		if o.Key == in.Prefix { // the folder's own marker object
			continue
		}
		body.Entries = append(body.Entries, entry(o))
	}
	if res.IsTruncated {
		body.NextCursor = res.NextContinuationToken
	}
	return result{body: body, count: len(body.Entries) + len(body.Folders)}
}

// search: objects whose key starts with Query, any depth, one page.
func (s *session) search(_ context.Context, in contracts.CrateRequestInput) result {
	if !validKey(in.Query, false) || len(in.Cursor) > 2048 {
		return fail(contracts.CrateErrBadKey)
	}
	res, err := s.core.ListObjectsV2(s.bucket, in.Query, "", in.Cursor, "", pageSize(in.PageSize))
	if err != nil {
		return fail(codeOf(err))
	}
	body := &contracts.CrateResultBody{}
	for _, o := range res.Contents {
		if strings.HasSuffix(o.Key, "/") && o.Size == 0 { // folder markers are not files
			continue
		}
		body.Entries = append(body.Entries, entry(o))
	}
	if res.IsTruncated {
		body.NextCursor = res.NextContinuationToken
	}
	return result{body: body, count: len(body.Entries)}
}

func (s *session) head(ctx context.Context, in contracts.CrateRequestInput) result {
	if !validKey(in.Key, false) {
		return fail(contracts.CrateErrBadKey)
	}
	o, err := s.c.StatObject(ctx, s.bucket, in.Key, minio.StatObjectOptions{})
	if err != nil {
		return fail(codeOf(err))
	}
	e := entry(o)
	e.Key = in.Key
	return result{body: &contracts.CrateResultBody{Head: &e}, count: 1, bytes: o.Size}
}

// presign signs one verb on one object for the public S3 host. It makes no network call.
func (s *session) presign(ctx context.Context, method, key string, params url.Values) (string, string, error) {
	u, err := s.pre.Presign(ctx, method, s.bucket, key, contracts.CratePresignTTLSeconds*time.Second, params)
	if err != nil {
		return "", "", err
	}
	exp := s.now().Add(contracts.CratePresignTTLSeconds * time.Second).UTC().Format(time.RFC3339)
	return u.String(), exp, nil
}

// download and preview. The object is checked first (a URL for a missing key is
// useless). A download is always an attachment. A preview is inline only for the
// allowlist, with the content type forced to the allowlisted one, so a stored text/html
// can never render on the S3 origin; anything else answers no_preview.
func (s *session) download(ctx context.Context, in contracts.CrateRequestInput) result {
	if !validKey(in.Key, false) {
		return fail(contracts.CrateErrBadKey)
	}
	o, err := s.c.StatObject(ctx, s.bucket, in.Key, minio.StatObjectOptions{})
	if err != nil {
		return fail(codeOf(err))
	}
	params := url.Values{}
	if in.Op == contracts.CrateOpPreview {
		ct, ok := previewType(o.ContentType, in.Key)
		if !ok {
			return fail(contracts.CrateErrNoPreview)
		}
		params.Set("response-content-type", ct)
		params.Set("response-content-disposition", "inline")
		params.Set("response-cache-control", "no-store")
	} else {
		params.Set("response-content-disposition", attachmentDisposition(in.Key))
		params.Set("response-content-type", "application/octet-stream")
		params.Set("response-cache-control", "no-store")
	}
	u, exp, err := s.presign(ctx, "GET", in.Key, params)
	if err != nil {
		return fail(codeInternal)
	}
	e := entry(o)
	e.Key = in.Key
	return result{body: &contracts.CrateResultBody{URL: u, ExpiresAt: exp, Head: &e}, count: 1, bytes: o.Size}
}

// mkdir: an empty object whose key ends in "/", under the parent folder.
func (s *session) mkdir(ctx context.Context, in contracts.CrateRequestInput) result {
	if !validFolderName(in.Key) || !validKey(in.Prefix, true) || (in.Prefix != "" && !strings.HasSuffix(in.Prefix, "/")) {
		return fail(contracts.CrateErrBadKey)
	}
	key := in.Prefix + in.Key + "/"
	if !validKey(key, false) {
		return fail(contracts.CrateErrBadKey)
	}
	_, err := s.c.PutObject(ctx, s.bucket, key, strings.NewReader(""), 0, minio.PutObjectOptions{ContentType: "application/x-directory"})
	if err != nil {
		return fail(codeOf(err))
	}
	return result{body: &contracts.CrateResultBody{Count: 1}, count: 1}
}

type victim struct {
	key  string
	size int64
}

// del removes the given keys, or every object under a folder. A folder holding more than
// one object first answers needs_confirm with the count; the same request with Confirm
// equal to that count then runs. One request removes at most CrateDeleteCap objects.
func (s *session) del(ctx context.Context, in contracts.CrateRequestInput) result {
	var victims []victim
	switch {
	case in.DeletePrefix:
		if in.Prefix == "" || !strings.HasSuffix(in.Prefix, "/") || !validKey(in.Prefix, false) || len(in.Keys) > 0 {
			return fail(contracts.CrateErrBadKey)
		}
		for o := range s.c.ListObjects(ctx, s.bucket, minio.ListObjectsOptions{Prefix: in.Prefix, Recursive: true}) {
			if o.Err != nil {
				return fail(codeOf(o.Err))
			}
			if len(victims) >= contracts.CrateDeleteCap {
				return fail(contracts.CrateErrTooLarge)
			}
			victims = append(victims, victim{o.Key, o.Size})
		}
		if len(victims) > 1 && in.Confirm != len(victims) {
			return result{
				body: &contracts.CrateResultBody{Count: len(victims), ErrorCode: contracts.CrateErrNeedsConfirm},
				code: contracts.CrateErrNeedsConfirm, count: len(victims),
			}
		}
	default:
		if len(in.Keys) == 0 || len(in.Keys) > contracts.CrateDeleteBatch {
			return fail(contracts.CrateErrBadRequest)
		}
		for _, k := range in.Keys {
			if !validKey(k, false) {
				return fail(contracts.CrateErrBadKey)
			}
			victims = append(victims, victim{key: k})
		}
		if len(victims) <= 20 { // sizes for the audit row; skipped for big batches
			for i := range victims {
				if o, err := s.c.StatObject(ctx, s.bucket, victims[i].key, minio.StatObjectOptions{}); err == nil {
					victims[i].size = o.Size
				}
			}
		}
	}
	if len(victims) == 0 {
		return result{body: &contracts.CrateResultBody{}}
	}
	ch := make(chan minio.ObjectInfo)
	go func() {
		defer close(ch)
		for _, v := range victims {
			select {
			case ch <- minio.ObjectInfo{Key: v.key}:
			case <-ctx.Done():
				return
			}
		}
	}()
	var first error
	for r := range s.c.RemoveObjects(ctx, s.bucket, ch, minio.RemoveObjectsOptions{}) {
		if r.Err != nil && first == nil {
			first = r.Err
		}
	}
	if first != nil {
		return fail(codeOf(first))
	}
	if ctx.Err() != nil {
		return fail(contracts.CrateErrInterrupted)
	}
	var total int64
	for _, v := range victims {
		total += v.size
	}
	return result{body: &contracts.CrateResultBody{Count: len(victims), Bytes: total}, count: len(victims), bytes: total}
}

// upload: one presigned PUT for an object of up to CrateSingleUploadMax bytes.
func (s *session) upload(ctx context.Context, in contracts.CrateRequestInput) result {
	if !validKey(in.Key, false) {
		return fail(contracts.CrateErrBadKey)
	}
	if in.Size < 0 || in.Size > contracts.CrateSingleUploadMax {
		return fail(contracts.CrateErrTooLarge)
	}
	if in.ContentType != "" && !validContentType(in.ContentType) {
		return fail(contracts.CrateErrBadRequest)
	}
	if err := s.h.Crates.UploadFits(ctx, s.crateID, in.Size); err != nil {
		return fail(codeOf(err))
	}
	u, exp, err := s.presign(ctx, "PUT", in.Key, nil)
	if err != nil {
		return fail(codeInternal)
	}
	return result{body: &contracts.CrateResultBody{URL: u, ExpiresAt: exp}, count: 1, bytes: in.Size}
}

func (s *session) uploadBegin(ctx context.Context, in contracts.CrateRequestInput) result {
	if !validKey(in.Key, false) {
		return fail(contracts.CrateErrBadKey)
	}
	if in.Size < 1 || in.Size > int64(contracts.CrateMaxParts)*contracts.CratePartSize {
		return fail(contracts.CrateErrTooLarge)
	}
	if in.ContentType != "" && !validContentType(in.ContentType) {
		return fail(contracts.CrateErrBadRequest)
	}
	if err := s.h.Crates.UploadFits(ctx, s.crateID, in.Size); err != nil {
		return fail(codeOf(err))
	}
	ct := in.ContentType
	if ct == "" {
		ct = "application/octet-stream"
	}
	id, err := s.core.NewMultipartUpload(ctx, s.bucket, in.Key, minio.PutObjectOptions{ContentType: ct})
	if err != nil {
		return fail(codeOf(err))
	}
	return result{body: &contracts.CrateResultBody{UploadID: id}, count: 1, bytes: in.Size}
}

// uploadPart: up to CratePartURLBatch presigned part PUTs. The upload must exist in this
// crate (a made-up id gets not_found, not a URL).
func (s *session) uploadPart(ctx context.Context, in contracts.CrateRequestInput) result {
	if !validKey(in.Key, false) {
		return fail(contracts.CrateErrBadKey)
	}
	if in.UploadID == "" || len(in.UploadID) > 512 || len(in.Parts) == 0 || len(in.Parts) > contracts.CratePartURLBatch {
		return fail(contracts.CrateErrBadRequest)
	}
	for _, n := range in.Parts {
		if n < 1 || n > contracts.CrateMaxParts {
			return fail(contracts.CrateErrBadRequest)
		}
	}
	if err := s.h.Crates.PartAllowed(ctx, s.crateID); err != nil {
		return fail(codeOf(err))
	}
	if _, err := s.core.ListObjectParts(ctx, s.bucket, in.Key, in.UploadID, 0, 1); err != nil {
		return fail(codeOf(err))
	}
	body := &contracts.CrateResultBody{UploadID: in.UploadID}
	for _, n := range in.Parts {
		p := url.Values{}
		p.Set("partNumber", strconv.Itoa(n))
		p.Set("uploadId", in.UploadID)
		u, exp, err := s.presign(ctx, "PUT", in.Key, p)
		if err != nil {
			return fail(codeInternal)
		}
		body.URLs = append(body.URLs, contracts.CratePartURL{Number: n, URL: u})
		body.ExpiresAt = exp
	}
	return result{body: body, count: len(body.URLs)}
}

// uploadComplete finishes the upload. Garage checks the quota only here, so a refusal
// (403) is quota_exceeded, and the unfinished upload is aborted so its parts do not
// linger.
func (s *session) uploadComplete(ctx context.Context, in contracts.CrateRequestInput) result {
	if !validKey(in.Key, false) {
		return fail(contracts.CrateErrBadKey)
	}
	if in.UploadID == "" || len(in.UploadID) > 512 || len(in.Done) == 0 || len(in.Done) > contracts.CrateMaxParts {
		return fail(contracts.CrateErrBadRequest)
	}
	parts := make([]minio.CompletePart, 0, len(in.Done))
	seen := map[int]bool{}
	for _, p := range in.Done {
		if p.Number < 1 || p.Number > contracts.CrateMaxParts || p.ETag == "" || seen[p.Number] {
			return fail(contracts.CrateErrBadRequest)
		}
		seen[p.Number] = true
		parts = append(parts, minio.CompletePart{PartNumber: p.Number, ETag: p.ETag})
	}
	sort.Slice(parts, func(i, j int) bool { return parts[i].PartNumber < parts[j].PartNumber })
	_, err := s.core.CompleteMultipartUpload(ctx, s.bucket, in.Key, in.UploadID, parts, minio.PutObjectOptions{})
	if err != nil {
		code := codeOf(err)
		if minio.ToErrorResponse(err).StatusCode == 403 {
			code = contracts.CrateErrQuotaExceeded
			actx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			_ = s.core.AbortMultipartUpload(actx, s.bucket, in.Key, in.UploadID)
			cancel()
		}
		return fail(code)
	}
	// CompleteMultipartUpload does not return the size; read it for the audit row.
	var size int64
	if o, err := s.c.StatObject(ctx, s.bucket, in.Key, minio.StatObjectOptions{}); err == nil {
		size = o.Size
	}
	return result{body: &contracts.CrateResultBody{Count: 1, Bytes: size}, count: 1, bytes: size}
}

// uploadAbort is idempotent: an upload that is already gone counts as aborted.
func (s *session) uploadAbort(ctx context.Context, in contracts.CrateRequestInput) result {
	if !validKey(in.Key, false) {
		return fail(contracts.CrateErrBadKey)
	}
	if in.UploadID == "" || len(in.UploadID) > 512 {
		return fail(contracts.CrateErrBadRequest)
	}
	if err := s.core.AbortMultipartUpload(ctx, s.bucket, in.Key, in.UploadID); err != nil {
		if c := codeOf(err); c != contracts.CrateErrNotFound {
			return fail(c)
		}
	}
	return result{body: &contracts.CrateResultBody{}}
}
