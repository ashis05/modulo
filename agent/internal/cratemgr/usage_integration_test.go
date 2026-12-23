//go:build integration

package cratemgr

import (
	"context"
	"io"
	"testing"
	"time"

	"github.com/ashis05/modulo/agent/internal/secrets"
	"github.com/minio/minio-go/v7"
)

// Quota refusal against the real Garage: sequential writes are refused exactly, the
// helper upload_begin calls says the same, and the answer is a fixed code.
func TestQuotaRefusalAndUploadFits(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	a := e.mustCreate("quota", 100)
	l := e.mustLink(a.ID, "S3_")
	c := e.client(l.GarageKeyID.String, e.linkSecret(l))
	const mb = 1 << 20
	for i := 0; i < 2; i++ {
		if err := e.put(c, a.S3Name.String, "big"+string(rune('0'+i)), 40*mb); err != nil {
			t.Fatalf("write %d: %v", i, err)
		}
	}
	if err := e.put(c, a.S3Name.String, "big2", 40*mb); !denied(err) {
		t.Fatalf("the third 40 MiB write must be refused (quota 100 MiB): %v", err)
	}
	if err := e.svc.UploadFits(ctx, a.ID, 10*mb); err != nil {
		t.Fatalf("10 MiB fits: %v", err)
	}
	err := e.svc.UploadFits(ctx, a.ID, 30*mb)
	if err != ErrQuotaExceeded || Code(err) != "quota_exceeded" || err.Error() != "quota_exceeded" {
		t.Fatalf("30 MiB must not fit: %v", err)
	}
	// Reads and deletes still work over quota.
	if err := c.RemoveObject(ctx, a.S3Name.String, "big0", minio.RemoveObjectOptions{}); err != nil {
		t.Fatalf("delete while full: %v", err)
	}
}

// Usage counts unfinished multipart bytes (Garage does not), flags over_quota with them,
// and the sweep aborts uploads older than the age (not before).
func TestUsageCountsUnfinishedPartsAndTheSweepAbortsOldUploads(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	a := e.mustCreate("multi", 100)
	l := e.mustLink(a.ID, "S3_")
	c := e.client(l.GarageKeyID.String, e.linkSecret(l))
	const mb = 1 << 20
	if err := e.put(c, a.S3Name.String, "stored", 50*mb); err != nil {
		t.Fatal(err)
	}
	core := minio.Core{Client: c}
	uid, err := core.NewMultipartUpload(ctx, a.S3Name.String, "pending", minio.PutObjectOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := core.PutObjectPart(ctx, a.S3Name.String, "pending", uid, 1, io.LimitReader(zeros{}, 25*mb), 25*mb, minio.PutObjectPartOptions{}); err != nil {
		t.Fatalf("a part is accepted: %v", err)
	}

	// 1. Fresh upload, under the quota (50 + 25 of 100): usage counts it, nothing is aborted.
	if err := e.svc.UsagePass(ctx); err != nil {
		t.Fatal(err)
	}
	row := e.getCrate(a.ID)
	if row.BytesUsed.Int64 != 50*mb || row.UnfinishedBytes.Int64 != 25*mb || row.OverQuota || row.UsageAt == nil {
		t.Fatalf("usage: bytes=%d unfinished=%d over=%v at=%v", row.BytesUsed.Int64, row.UnfinishedBytes.Int64, row.OverQuota, row.UsageAt)
	}
	h, _ := e.svc.S3.Open(row.GarageKeyID.String, secrets.NewSecret(e.browseSecret(row)))
	if ups, _ := h.ListUploads(ctx, a.S3Name.String); len(ups) != 1 {
		t.Fatalf("a fresh upload must not be aborted: %d", len(ups))
	}

	// 2. 3 hours later (the age is 2 h) it is aborted; the next pass sees it gone and clears the flag.
	e.svc.Now = func() time.Time { return time.Now().Add(3 * time.Hour) }
	if err := e.svc.UsagePass(ctx); err != nil {
		t.Fatal(err)
	}
	if ups, _ := h.ListUploads(ctx, a.S3Name.String); len(ups) != 0 {
		t.Fatalf("the old upload must be aborted: %d", len(ups))
	}
	if err := e.svc.UsagePass(ctx); err != nil {
		t.Fatal(err)
	}
	row = e.getCrate(a.ID)
	if row.UnfinishedBytes.Int64 != 0 || row.OverQuota {
		t.Fatalf("after the sweep: unfinished=%d over=%v", row.UnfinishedBytes.Int64, row.OverQuota)
	}
	e.noSecretsInLogs()
}

// Parts parked beyond the quota are aborted on the next usage pass even when fresh, and
// upload_part's cheap check then refuses until usage says otherwise.
func TestUsageAbortsFreshUploadsOfACrateAtItsQuota(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	a := e.mustCreate("parked", 100)
	l := e.mustLink(a.ID, "S3_")
	c := e.client(l.GarageKeyID.String, e.linkSecret(l))
	const mb = 1 << 20
	core := minio.Core{Client: c}
	for _, key := range []string{"p1", "p2"} {
		uid, err := core.NewMultipartUpload(ctx, a.S3Name.String, key, minio.PutObjectOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := core.PutObjectPart(ctx, a.S3Name.String, key, uid, 1, io.LimitReader(zeros{}, 60*mb), 60*mb, minio.PutObjectPartOptions{}); err != nil {
			t.Fatalf("parts past the quota are accepted by Garage: %v", err)
		}
	}
	// A second crate under its quota keeps its fresh upload.
	b := e.mustCreate("calm", 100)
	lb := e.mustLink(b.ID, "T3_")
	cb := e.client(lb.GarageKeyID.String, e.linkSecret(lb))
	if _, err := (minio.Core{Client: cb}).NewMultipartUpload(ctx, b.S3Name.String, "ok", minio.PutObjectOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := e.svc.UsagePass(ctx); err != nil {
		t.Fatal(err)
	}
	row := e.getCrate(a.ID)
	h, _ := e.svc.S3.Open(row.GarageKeyID.String, secrets.NewSecret(e.browseSecret(row)))
	if ups, _ := h.ListUploads(ctx, a.S3Name.String); len(ups) != 0 {
		t.Fatalf("fresh uploads of a crate at its quota must all be aborted: %d", len(ups))
	}
	if row.UnfinishedBytes.Int64 != 0 || row.OverQuota {
		t.Fatalf("flags after the abort: unfinished=%d over=%v", row.UnfinishedBytes.Int64, row.OverQuota)
	}
	rb := e.getCrate(b.ID)
	hb, _ := e.svc.S3.Open(rb.GarageKeyID.String, secrets.NewSecret(e.browseSecret(rb)))
	if ups, _ := hb.ListUploads(ctx, b.S3Name.String); len(ups) != 1 {
		t.Fatalf("an upload of a crate under quota is kept: %d", len(ups))
	}
}

// PartAllowed refuses at quota (last-known figures) and below the free-space floor; the
// floor also refuses UploadFits.
func TestPartAllowedAndTheFloorGate(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	a := e.mustCreate("gate", 100)
	if err := e.svc.PartAllowed(ctx, a.ID); err != nil {
		t.Fatalf("fresh crate: %v", err)
	}
	if _, err := e.pool.Exec(ctx, `UPDATE buckets SET bytes_used = 70 * 1048576, unfinished_bytes = 30 * 1048576 WHERE id = $1`, a.ID); err != nil {
		t.Fatal(err)
	}
	if err := e.svc.PartAllowed(ctx, a.ID); Code(err) != "quota_exceeded" {
		t.Fatalf("at quota: %v", err)
	}
	if _, err := e.pool.Exec(ctx, `UPDATE buckets SET bytes_used = 0, unfinished_bytes = 0 WHERE id = $1`, a.ID); err != nil {
		t.Fatal(err)
	}
	e.svc.FreeFloorBytes = 1 << 60
	defer func() { e.svc.FreeFloorBytes = 0 }()
	if err := e.svc.PartAllowed(ctx, a.ID); Code(err) != "low_disk" {
		t.Fatalf("below the floor (part): %v", err)
	}
	if err := e.svc.UploadFits(ctx, a.ID, 1); Code(err) != "low_disk" {
		t.Fatalf("below the floor (begin/single): %v", err)
	}
}

// Below the floor the usage pass aborts every unfinished upload, however fresh and
// however small.
func TestUsagePassBelowTheFloorAbortsEverything(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	a := e.mustCreate("floor", 100)
	l := e.mustLink(a.ID, "S3_")
	c := e.client(l.GarageKeyID.String, e.linkSecret(l))
	if _, err := (minio.Core{Client: c}).NewMultipartUpload(ctx, a.S3Name.String, "x", minio.PutObjectOptions{}); err != nil {
		t.Fatal(err)
	}
	e.svc.FreeFloorBytes = 1 << 60
	defer func() { e.svc.FreeFloorBytes = 0 }()
	if err := e.svc.UsagePass(ctx); err != nil {
		t.Fatal(err)
	}
	row := e.getCrate(a.ID)
	h, _ := e.svc.S3.Open(row.GarageKeyID.String, secrets.NewSecret(e.browseSecret(row)))
	if ups, _ := h.ListUploads(ctx, a.S3Name.String); len(ups) != 0 {
		t.Fatalf("uploads must be aborted below the floor: %d", len(ups))
	}
}
