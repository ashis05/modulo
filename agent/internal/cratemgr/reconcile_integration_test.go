//go:build integration

package cratemgr

import (
	"context"
	"strings"
	"testing"

	"github.com/ashis05/modulo/agent/internal/garage"
	"github.com/ashis05/modulo/agent/internal/secrets"
	"github.com/ashis05/modulo/contracts"
)

func TestReconcileDeletesOnlyOrphanModuloKeys(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	a := e.mustCreate("rec", 100)
	l := e.mustLink(a.ID, "S3_")
	sec := secrets.NewSecret(strings.Repeat("a", 64))
	mk := func(name string) string {
		id, _, _ := newKey()
		if err := e.admin.ImportKey(ctx, name, id, sec); err != nil {
			t.Fatal(err)
		}
		return id
	}
	orphan := mk(e.svc.keyPrefix() + "orphan") // a link whose row cascaded away
	foreign := mk("someone-elses-key")         // not ours: never touched
	if err := e.svc.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := e.admin.GetKey(ctx, orphan, false); !garage.IsNotFound(err) {
		t.Fatalf("the orphan survived: %v", err)
	}
	for name, id := range map[string]string{"foreign": foreign, "browse": a.GarageKeyID.String, "link": l.GarageKeyID.String} {
		if _, err := e.admin.GetKey(ctx, id, false); err != nil {
			t.Fatalf("%s key was deleted: %v", name, err)
		}
	}
	// App rows cascade without calling Garage: the reconcile revokes the key.
	if _, err := e.pool.Exec(ctx, `UPDATE apps SET status = 'active' WHERE id = $1`, e.app); err != nil {
		t.Fatal(err)
	}
	if _, err := e.pool.Exec(ctx, `DELETE FROM bucket_links WHERE id = $1`, l.ID); err != nil {
		t.Fatal(err)
	}
	if err := e.svc.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := e.admin.GetKey(ctx, l.GarageKeyID.String, false); !garage.IsNotFound(err) {
		t.Fatalf("a cascaded link's key must be revoked: %v", err)
	}
	_ = e.admin.DeleteKey(ctx, foreign)
	e.noSecretsInLogs()
}

// A deleted key id can never be imported again (409 forever), so a lost key is replaced
// under a fresh id, sealed first.
func TestReconcileReplacesAKeyDeletedFromGarage(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	a := e.mustCreate("heal", 100)
	l := e.mustLink(a.ID, "S3_")
	if err := e.admin.DeleteKey(ctx, l.GarageKeyID.String); err != nil {
		t.Fatal(err)
	}
	if err := e.admin.DeleteKey(ctx, a.GarageKeyID.String); err != nil {
		t.Fatal(err)
	}
	if err := e.svc.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	l2, a2 := e.getLink(l.ID), e.getCrate(a.ID)
	if l2.GarageKeyID == l.GarageKeyID || a2.GarageKeyID == a.GarageKeyID || !ValidKeyID(l2.GarageKeyID.String) {
		t.Fatal("deleted ids must be replaced by fresh ones")
	}
	c := e.client(l2.GarageKeyID.String, e.linkSecret(l2))
	if err := e.put(c, a.S3Name.String, "after-heal", 4); err != nil {
		t.Fatalf("the healed link key does not work: %v", err)
	}
	// And a second pass changes nothing.
	if err := e.svc.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	if again := e.getLink(l.ID); again.GarageKeyID != l2.GarageKeyID {
		t.Fatal("a healthy pass must not touch keys")
	}
	e.noSecretsInLogs()
}

// A key that exists with the sealed id but another secret cannot be taken over: a fresh id
// is used. And a key left by a crash between import and the next step is adopted.
func TestProvisionAdoptsOurKeyAndRefusesAForeignSecret(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	a := e.mustCreate("adopt", 100)

	// Crash simulation: sealed in the row, imported, then the job died. The retry finds it.
	l1 := e.link(a.ID, "ONE_S3_")
	id, secret, _ := newKey()
	sealed, keyID, _ := e.svc.Sealer.SealOwn([]byte(secret))
	if _, err := e.pool.Exec(ctx, `UPDATE bucket_links SET garage_key_id=$2, sealed_secret=$3, key_id=$4 WHERE id=$1`, l1, id, sealed, keyID); err != nil {
		t.Fatal(err)
	}
	if err := e.admin.ImportKey(ctx, e.svc.linkKeyName(l1), id, secrets.NewSecret(secret)); err != nil {
		t.Fatal(err)
	}
	if err := e.runLink(contracts.JobCrateLink, l1, e.dev); err != nil {
		t.Fatalf("retry after a crash: %v", err)
	}
	if got := e.getLink(l1); got.GarageKeyID.String != id || got.Status != "ready" {
		t.Fatalf("our key must be adopted, got %s %s", got.GarageKeyID.String, got.Status)
	}

	// The same id exists with another secret: never adopted, replaced under a fresh id.
	b := e.mustCreate("adopt2", 100)
	l2 := e.link(b.ID, "TWO_S3_")
	id2, secret2, _ := newKey()
	sealed2, keyID2, _ := e.svc.Sealer.SealOwn([]byte(secret2))
	_, _ = e.pool.Exec(ctx, `UPDATE bucket_links SET garage_key_id=$2, sealed_secret=$3, key_id=$4 WHERE id=$1`, l2, id2, sealed2, keyID2)
	if err := e.admin.ImportKey(ctx, "modulo-someone", id2, secrets.NewSecret(strings.Repeat("e", 64))); err != nil {
		t.Fatal(err)
	}
	if err := e.runLink(contracts.JobCrateLink, l2, e.dev); err != nil {
		t.Fatal(err)
	}
	if got := e.getLink(l2); got.GarageKeyID.String == id2 || got.Status != "ready" {
		t.Fatalf("a foreign secret must force a fresh id: %s", got.GarageKeyID.String)
	}
	_ = e.admin.DeleteKey(ctx, id2)
	e.noSecretsInLogs()
}

func TestReconcileRoutesAndRevokingAndDeletingWork(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	a := e.mustCreate("route", 100)
	l := e.mustLink(a.ID, "S3_")
	// The route file is rewritten when it goes missing.
	_ = e.svc.Routes.Remove(ctx)
	if err := e.svc.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	if _, ok := e.s3yml(); !ok {
		t.Fatal("reconcile must restore s3.yml while a crate is ready")
	}
	// A revoking link (the unlink job never ran) is finished.
	_, _ = e.pool.Exec(ctx, `UPDATE bucket_links SET status = 'revoking' WHERE id = $1`, l.ID)
	if err := e.svc.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := e.q.GetBucketLink(ctx, l.ID); err == nil {
		t.Fatal("the revoking link must be finished")
	}
	if _, err := e.admin.GetKey(ctx, l.GarageKeyID.String, false); !garage.IsNotFound(err) {
		t.Fatal("its key must be deleted")
	}
	// A deleting crate (the delete job died) is finished and the route goes with the last crate.
	_, _ = e.pool.Exec(ctx, `UPDATE buckets SET status = 'deleting' WHERE id = $1`, a.ID)
	if err := e.svc.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := e.q.GetBucket(ctx, a.ID); err == nil {
		t.Fatal("the deleting crate must be finished")
	}
	if _, ok := e.s3yml(); ok {
		t.Fatal("no ready crate: no route")
	}
}

func TestReconcileReappliesQuotaAndHoldsBackARaiseOnLowDisk(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	a := e.mustCreate("quotas", 100)
	// The panel raised the quota; the reconcile applies it.
	_, _ = e.pool.Exec(ctx, `UPDATE buckets SET quota_mb = 200 WHERE id = $1`, a.ID)
	if err := e.svc.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	gb, _ := e.admin.GetBucketByAlias(ctx, a.S3Name.String)
	if gb.MaxSize == nil || *gb.MaxSize != 200<<20 {
		t.Fatalf("quota not applied: %v", gb.MaxSize)
	}
	// Another raise while the disk is low is held back, with a visible reason.
	e.svc.FreeFloorBytes = 1 << 60
	_, _ = e.pool.Exec(ctx, `UPDATE buckets SET quota_mb = 300 WHERE id = $1`, a.ID)
	if err := e.svc.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	gb, _ = e.admin.GetBucketByAlias(ctx, a.S3Name.String)
	if *gb.MaxSize != 200<<20 || !strings.Contains(e.getCrate(a.ID).Error.String, "low on disk") {
		t.Fatalf("the raise must wait: %d %q", *gb.MaxSize, e.getCrate(a.ID).Error.String)
	}
	// A decrease is never blocked; with room again the raise goes through and the note clears.
	e.svc.FreeFloorBytes = 0
	if err := e.svc.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	gb, _ = e.admin.GetBucketByAlias(ctx, a.S3Name.String)
	if *gb.MaxSize != 300<<20 {
		t.Fatalf("quota %d", *gb.MaxSize)
	}
	if err := e.svc.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	if got := e.getCrate(a.ID); got.Error.Valid {
		t.Fatalf("the note must clear: %q", got.Error.String)
	}
}

// A fresh Garage in front of a restored database (an empty volume): the bucket comes
// back empty, every sealed key is imported again under its own id.
func TestReconcileHealsAWipedGarageFromTheSealedRows(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	f := garage.NewFake()
	e.svc.Garage = f
	e.svc.S3 = f
	st, _ := f.ClusterStatus(ctx)
	_ = f.ApplySingleNodeLayout(ctx, st.NodeID, 1)
	a := e.mustCreate("fresh", 100)
	l := e.mustLink(a.ID, "S3_")
	f.PutObject(a.S3Name.String, "x", 5)
	f.WipeAll() // a new machine: no buckets, no keys, no burned ids
	if err := e.svc.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	gb, err := f.GetBucketByAlias(ctx, a.S3Name.String)
	if err != nil || gb.Objects != 0 || gb.MaxSize == nil || *gb.MaxSize != 100<<20 {
		t.Fatalf("bucket not recreated: %+v %v", gb, err)
	}
	if got := e.getLink(l.ID); got.GarageKeyID != l.GarageKeyID {
		t.Fatal("a restore must re-import the SAME ids (the apps hold them)")
	}
	if !f.HasKey(l.GarageKeyID.String) || !f.HasKey(a.GarageKeyID.String) {
		t.Fatal("keys not imported again")
	}
	if p, ok := f.Perms(a.S3Name.String, l.GarageKeyID.String); !ok || !p.Read || !p.Write || p.Owner {
		t.Fatalf("link perms %+v", p)
	}
	if p, _ := f.Perms(a.S3Name.String, a.GarageKeyID.String); p.Owner || !p.Write {
		t.Fatalf("browse perms %+v", p)
	}
	if o := f.CORSOrigins(a.S3Name.String); len(o) != 1 || o[0] != panelOrigin {
		t.Fatalf("CORS %v", o)
	}
}
