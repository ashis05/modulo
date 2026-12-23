//go:build integration

package cratemgr

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/agent/internal/garage"
	"github.com/ashis05/modulo/agent/internal/queue"
	"github.com/ashis05/modulo/agent/internal/secrets"
	"github.com/ashis05/modulo/contracts"
	"github.com/google/uuid"
	"github.com/minio/minio-go/v7"
)

func TestCreateMakesBucketQuotaKeyCorsAndRoute(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	if _, ok := e.s3yml(); ok {
		t.Fatal("s3.yml must not exist before a crate is ready")
	}
	b := e.mustCreate("uploads", 100)

	// The bucket, named from the row id, with the quota in bytes and the object cap.
	if !strings.HasPrefix(b.S3Name.String, "uploads-") {
		t.Fatalf("s3 name %q", b.S3Name.String)
	}
	gb, err := e.admin.GetBucketByAlias(ctx, b.S3Name.String)
	if err != nil {
		t.Fatal(err)
	}
	if gb.MaxSize == nil || *gb.MaxSize != 100<<20 || gb.MaxObjects == nil || *gb.MaxObjects != contracts.CrateMaxObjects {
		t.Fatalf("quotas %v %v", gb.MaxSize, gb.MaxObjects)
	}
	// The browse key is sealed in the row, has Garage's key shape, read and write, and no owner.
	if !ValidKeyID(b.GarageKeyID.String) || len(b.SealedBrowseSecret) == 0 || !b.KeyID.Valid {
		t.Fatalf("browse key not sealed: %+v", b)
	}
	var perms garage.Permissions
	for _, k := range gb.Keys {
		if k.AccessKeyID == b.GarageKeyID.String {
			perms = k.Perms
		}
	}
	if !perms.Read || !perms.Write || perms.Owner {
		t.Fatalf("browse key permissions %+v: owner must be removed after CORS", perms)
	}
	// The browse key really works.
	sec, _ := e.svc.Sealer.OpenSealed(b.SealedBrowseSecret, b.KeyID.String)
	if err := e.put(e.client(b.GarageKeyID.String, sec.Value()), b.S3Name.String, "hello.txt", 5); err != nil {
		t.Fatalf("browse key cannot write: %v", err)
	}
	// CORS persisted after owner was removed: the panel origin passes a preflight, another does not.
	preflight := func(origin string) int {
		req, _ := http.NewRequest(http.MethodOptions, e.s3URL+"/"+b.S3Name.String+"/x", nil)
		req.Header.Set("Origin", origin)
		req.Header.Set("Access-Control-Request-Method", "PUT")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode == 200 && resp.Header.Get("Access-Control-Allow-Origin") != origin {
			t.Fatalf("allow-origin %q", resp.Header.Get("Access-Control-Allow-Origin"))
		}
		return resp.StatusCode
	}
	if c := preflight(panelOrigin); c != 200 {
		t.Fatalf("panel origin preflight = %d", c)
	}
	if c := preflight("https://evil.test"); c != 403 {
		t.Fatalf("another origin preflight = %d", c)
	}
	// The route file exists now, from platform_settings.base_domain.
	y, ok := e.s3yml()
	if !ok || !strings.Contains(y, "Host(`s3.platform.test`)") || !strings.Contains(y, "ClientIP(`172.28.0.0/16`)") {
		t.Fatalf("s3.yml: ok=%v\n%s", ok, y)
	}
	// A second run is a no-op (repeat safe), and so is a run on a ready crate.
	if err := e.runCrate(contracts.JobCrateCreate, b.ID, e.dev); err != nil {
		t.Fatal(err)
	}
	if again := e.getCrate(b.ID); again.GarageKeyID != b.GarageKeyID {
		t.Fatal("a repeat made a new key")
	}
	// An audit row, names only.
	var n int
	_ = e.pool.QueryRow(ctx, `SELECT count(*) FROM audit_log WHERE action = 'crate.created' AND target = 'uploads'`).Scan(&n)
	if n != 1 {
		t.Fatalf("audit rows %d", n)
	}
	e.noSecretsInLogs()
}

func TestCreateRoleRecheck(t *testing.T) {
	e := newEnv(t)
	for name, who := range map[string]uuid.UUID{"viewer": e.viewer} {
		id := e.crate("c-"+name, 100)
		err := e.runCrate(contracts.JobCrateCreate, id, who)
		if err == nil || !queue.IsPermanent(err) {
			t.Fatalf("%s: err = %v", name, err)
		}
		if _, gerr := e.admin.GetBucketByAlias(context.Background(), e.getCrate(id).S3Name.String); !garage.IsNotFound(gerr) {
			t.Fatalf("%s: a refused create made a bucket (%v)", name, gerr)
		}
	}
	// A system job with no requester may only finish a modulo.yml crate.
	id := e.crate("sys", 100)
	if err := e.runCrate(contracts.JobCrateCreate, id, uuid.Nil); err == nil || !queue.IsPermanent(err) {
		t.Fatalf("no requester on a panel crate: %v", err)
	}
	// A blocked user is refused too.
	blocked := e.dev
	_, _ = e.pool.Exec(context.Background(), `INSERT INTO access_rules (kind, match_type, value) SELECT 'block', 'github_login', lower(login) FROM users WHERE id = $1`, blocked)
	if err := e.runCrate(contracts.JobCrateCreate, id, blocked); err == nil || !queue.IsPermanent(err) {
		t.Fatalf("blocked user: %v", err)
	}
}

func TestCreateRefusedBelowTheFreeSpaceFloor(t *testing.T) {
	e := newEnv(t)
	e.svc.FreeFloorBytes = 1 << 60
	id := e.crate("low", 100)
	err := e.runCrate(contracts.JobCrateCreate, id, e.dev)
	if err == nil || !queue.IsPermanent(err) {
		t.Fatalf("err = %v", err)
	}
	row := e.getCrate(id)
	if row.Status != "error" || !strings.Contains(row.Error.String, "low on disk space") {
		t.Fatalf("row %s %q", row.Status, row.Error.String)
	}
	if _, gerr := e.admin.GetBucketByAlias(context.Background(), row.S3Name.String); !garage.IsNotFound(gerr) {
		t.Fatalf("the floor must stop the bucket: %v", gerr)
	}
	if _, ok := e.s3yml(); ok {
		t.Fatal("no route without a ready crate")
	}
	// With room again, Retry works from the error state.
	e.svc.FreeFloorBytes = 0
	if err := e.runCrate(contracts.JobCrateCreate, id, e.dev); err != nil {
		t.Fatal(err)
	}
	if got := e.getCrate(id); got.Status != "ready" || got.Error.Valid {
		t.Fatalf("after retry: %s %q", got.Status, got.Error.String)
	}
}

func TestGarageDownFailsWithAFixedMessage(t *testing.T) {
	e := newEnv(t)
	dead, _ := garage.NewClient("http://127.0.0.1:1", garageToken(), &http.Client{Timeout: time.Second})
	e.svc.Garage = dead
	id := e.crate("down", 100)
	err := e.runCrate(contracts.JobCrateCreate, id, e.dev)
	if err == nil {
		t.Fatal("want an error")
	}
	row := e.getCrate(id)
	if row.Status != "error" || strings.Contains(row.Error.String, "127.0.0.1") || strings.Contains(row.Error.String, "http") {
		t.Fatalf("row %s %q", row.Status, row.Error.String)
	}
	if Code(err) != contracts.CrateErrGarageUnavailable {
		t.Fatalf("code %q (%v)", Code(err), err)
	}
	// A Service with no Garage at all (crates off) fails permanently with the code in the text.
	e.svc.Garage = nil
	err = e.runCrate(contracts.JobCrateCreate, id, e.dev)
	if err == nil || !queue.IsPermanent(err) || !strings.Contains(err.Error(), contracts.CrateErrGarageUnavailable) {
		t.Fatalf("crates off: %v", err)
	}
}

func TestLinkUnlinkAndCrossBucketIsolation(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	a := e.mustCreate("alpha", 100)
	b := e.mustCreate("beta", 100)
	la := e.mustLink(a.ID, "S3_")

	// The link key is sealed, has the right shape, read+write on alpha only, never owner.
	if !ValidKeyID(la.GarageKeyID.String) || len(la.SealedSecret) == 0 {
		t.Fatalf("link not sealed: %+v", la)
	}
	gbA, _ := e.admin.GetBucketByAlias(ctx, a.S3Name.String)
	var perms garage.Permissions
	for _, k := range gbA.Keys {
		if k.AccessKeyID == la.GarageKeyID.String {
			perms = k.Perms
		}
	}
	if !perms.Read || !perms.Write || perms.Owner {
		t.Fatalf("link key permissions %+v", perms)
	}
	// It works on alpha: write, read back.
	c := e.client(la.GarageKeyID.String, e.linkSecret(la))
	if err := e.put(c, a.S3Name.String, "dir/file.txt", 1234); err != nil {
		t.Fatalf("link key cannot write: %v", err)
	}
	st, err := c.StatObject(ctx, a.S3Name.String, "dir/file.txt", minio.StatObjectOptions{})
	if err != nil || st.Size != 1234 {
		t.Fatalf("read back: %v %+v", err, st)
	}
	// It does not work on beta: write, stat and list are all 403.
	if err := e.put(c, b.S3Name.String, "x", 1); !denied(err) {
		t.Fatalf("cross-bucket write: %v", err)
	}
	if _, err := c.StatObject(ctx, b.S3Name.String, "x", minio.StatObjectOptions{}); !denied(err) {
		t.Fatalf("cross-bucket stat: %v", err)
	}
	for o := range c.ListObjects(ctx, b.S3Name.String, minio.ListObjectsOptions{}) {
		if !denied(o.Err) {
			t.Fatalf("cross-bucket list: %v", o.Err)
		}
		break
	}
	// A link key cannot make CORS rules either (no owner).
	if err := c.SetBucketCors(ctx, a.S3Name.String, nil); err == nil {
		t.Fatal("a link key must not be owner")
	}

	// Link job repeat is safe and keeps the key.
	if err := e.runLink(contracts.JobCrateLink, la.ID, e.dev); err != nil {
		t.Fatal(err)
	}
	if e.getLink(la.ID).GarageKeyID != la.GarageKeyID {
		t.Fatal("a repeat made a new key")
	}
	// A viewer may not link.
	lv := e.link(b.ID, "VIEW_S3_")
	if err := e.runLink(contracts.JobCrateLink, lv, e.viewer); err == nil || !queue.IsPermanent(err) {
		t.Fatalf("viewer link: %v", err)
	}

	// Unlink: the panel set revoking; the key dies at once, even for a running container.
	if _, err := e.pool.Exec(ctx, `UPDATE bucket_links SET status = 'revoking' WHERE id = $1`, la.ID); err != nil {
		t.Fatal(err)
	}
	if err := e.runLink(contracts.JobCrateUnlink, la.ID, e.dev); err != nil {
		t.Fatal(err)
	}
	if err := e.put(c, a.S3Name.String, "after.txt", 1); !denied(err) {
		t.Fatalf("the unlinked key still writes: %v", err)
	}
	if _, err := c.StatObject(ctx, a.S3Name.String, "dir/file.txt", minio.StatObjectOptions{}); !denied(err) {
		t.Fatalf("the unlinked key still reads: %v", err)
	}
	if _, err := e.q.GetBucketLink(ctx, la.ID); err == nil {
		t.Fatal("the link row is still there")
	}
	if _, err := e.admin.GetKey(ctx, la.GarageKeyID.String, false); !garage.IsNotFound(err) {
		t.Fatalf("the key is still in Garage: %v", err)
	}
	// The crate and its data stay.
	if st, err := e.client(a.GarageKeyID.String, e.browseSecret(a)).StatObject(ctx, a.S3Name.String, "dir/file.txt", minio.StatObjectOptions{}); err != nil || st.Size != 1234 {
		t.Fatalf("the data must stay: %v", err)
	}
	// Unlinking again (the row is gone) is a quiet no-op.
	if err := e.runLink(contracts.JobCrateUnlink, la.ID, e.dev); err != nil {
		t.Fatal(err)
	}
	e.noSecretsInLogs()
}

func TestRotateKeepsTheOldKeyUntilTheRedeployIsLive(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	a := e.mustCreate("rot", 100)
	l := e.mustLink(a.ID, "S3_")
	oldKey, oldSecret := l.GarageKeyID.String, e.linkSecret(l)
	e.rd.targets = []RedeployTarget{{AppID: e.app, ProjectID: e.project}}

	// Only an admin may rotate.
	if err := e.runLink(contracts.JobCrateRotate, l.ID, e.dev); err == nil || !queue.IsPermanent(err) {
		t.Fatalf("developer rotate: %v", err)
	}
	if err := e.runLink(contracts.JobCrateRotate, l.ID, e.adm); err != nil {
		t.Fatalf("rotate: %v", err)
	}
	r := e.getLink(l.ID)
	if r.GarageKeyID.String == oldKey || !ValidKeyID(r.GarageKeyID.String) || r.RetiringKeyID.String != oldKey || r.RotatedAt == nil || r.Status != "ready" {
		t.Fatalf("rotated link: %+v", r)
	}
	if len(e.rd.queued) != 1 || e.rd.queued[0] != e.app {
		t.Fatalf("redeploys queued: %v", e.rd.queued)
	}
	// Both keys work for now: the old container keeps running until the redeploy is live.
	oldC := e.client(oldKey, oldSecret)
	newC := e.client(r.GarageKeyID.String, e.linkSecret(r))
	if err := e.put(oldC, a.S3Name.String, "old.txt", 3); err != nil {
		t.Fatalf("the old key must still work: %v", err)
	}
	if err := e.put(newC, a.S3Name.String, "new.txt", 3); err != nil {
		t.Fatalf("the new key: %v", err)
	}
	// The new key is read and write, never owner.
	gb, _ := e.admin.GetBucketByAlias(ctx, a.S3Name.String)
	for _, k := range gb.Keys {
		if k.AccessKeyID == r.GarageKeyID.String && (k.Perms.Owner || !k.Perms.Read || !k.Perms.Write) {
			t.Fatalf("new key permissions %+v", k.Perms)
		}
	}
	// A retry of the same job (a crash after the swap) continues: no second rotation. The
	// retry's job was created before the swap, so it sees the swap as its own.
	retry := db.Job{Type: string(contracts.JobCrateRotate), CreatedAt: r.RotatedAt.Add(-time.Second),
		ProjectID: uuid.NullUUID{UUID: e.project, Valid: true}, RequestedBy: uuid.NullUUID{UUID: e.adm, Valid: true}}
	retry.Payload, _ = json.Marshal(contracts.CrateLinkPayload{LinkID: l.ID.String()})
	if err := e.svc.HandleRotate(ctx, retry); err != nil {
		t.Fatalf("the retry: %v", err)
	}
	if same := e.getLink(l.ID); same.GarageKeyID != r.GarageKeyID || same.RetiringKeyID.String != oldKey {
		t.Fatal("a retry of the same job must not rotate again")
	}
	if len(e.rd.queued) != 2 {
		t.Fatalf("the retry queues the redeploy again (idempotent upstream): %v", e.rd.queued)
	}
	// ...but a NEW job while a retirement is open retires the old key and rotates again.
	if err := e.runLink(contracts.JobCrateRotate, l.ID, e.adm); err != nil {
		t.Fatalf("a second rotate: %v", err)
	}
	third := e.getLink(l.ID)
	if third.GarageKeyID == r.GarageKeyID && third.RetiringKeyID.String == oldKey {
		t.Fatal("a new rotate job must start a new rotation")
	}
	if _, err := e.admin.GetKey(ctx, oldKey, false); !garage.IsNotFound(err) {
		t.Fatalf("the first old key must be retired by the next rotation: %v", err)
	}
	e.noSecretsInLogs()
}

func TestRetirementWaitsForALiveDeploymentThenDeletesTheOldKey(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	a := e.mustCreate("ret", 100)
	l := e.mustLink(a.ID, "S3_")
	oldKey := l.GarageKeyID.String
	if err := e.runLink(contracts.JobCrateRotate, l.ID, e.adm); err != nil {
		t.Fatal(err)
	}
	r := e.getLink(l.ID)
	if r.RetiringKeyID.String != oldKey {
		t.Fatal("old key not parked")
	}
	// The app has no live deployment in this test, so the old key is due at once.
	// First make it NOT due: give the app a live deployment that started before the rotation.
	build := e.insertLiveDeployment(time.Now().Add(-time.Hour))
	_ = build
	if err := e.svc.retireDue(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := e.admin.GetKey(ctx, oldKey, false); err != nil {
		t.Fatalf("the old key must stay while the live deployment predates the rotation: %v", err)
	}
	// A deployment that started after the rotation is live: the old key goes.
	e.insertLiveDeployment(time.Now().Add(time.Second))
	e.svc.Now = func() time.Time { return time.Now().Add(time.Minute) }
	if err := e.svc.retireDue(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := e.admin.GetKey(ctx, oldKey, false); !garage.IsNotFound(err) {
		t.Fatalf("the old key must be deleted: %v", err)
	}
	if got := e.getLink(l.ID); got.RetiringKeyID.Valid {
		t.Fatal("the retiring marker is still set")
	}

	// And the one-hour cap: with a live deployment that predates the rotation, it still goes after RetireAfter.
	if err := e.runLink(contracts.JobCrateRotate, l.ID, e.adm); err != nil {
		t.Fatal(err)
	}
	r2 := e.getLink(l.ID)
	e.insertLiveDeployment(time.Now().Add(-time.Hour))
	e.svc.Now = func() time.Time { return time.Now().Add(30 * time.Minute) }
	_ = e.svc.retireDue(ctx)
	if _, err := e.admin.GetKey(ctx, r2.RetiringKeyID.String, false); err != nil {
		t.Fatal("not due at 30 minutes")
	}
	e.svc.Now = func() time.Time { return time.Now().Add(61 * time.Minute) }
	if err := e.svc.retireDue(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := e.admin.GetKey(ctx, r2.RetiringKeyID.String, false); !garage.IsNotFound(err) {
		t.Fatalf("due after RetireAfter: %v", err)
	}
}

// insertLiveDeployment makes a build and a live deployment of the test app that started at at.
func (e *env) insertLiveDeployment(at time.Time) uuid.UUID {
	e.t.Helper()
	ctx := context.Background()
	var build, dep uuid.UUID
	if err := e.pool.QueryRow(ctx, `INSERT INTO builds (app_id, trigger, status) VALUES ($1, 'manual', 'succeeded') RETURNING id`, e.app).Scan(&build); err != nil {
		e.t.Fatal(err)
	}
	if _, err := e.pool.Exec(ctx, `UPDATE deployments SET status = 'superseded' WHERE app_id = $1 AND status = 'live'`, e.app); err != nil {
		e.t.Fatal(err)
	}
	if err := e.pool.QueryRow(ctx, `INSERT INTO deployments (app_id, build_id, trigger, status, image_ref, started_at, live_at) VALUES ($1, $2, 'redeploy', 'live', 'img', $3, $3) RETURNING id`,
		e.app, build, at).Scan(&dep); err != nil {
		e.t.Fatal(err)
	}
	if _, err := e.pool.Exec(ctx, `UPDATE apps SET current_deployment_id = $2 WHERE id = $1`, e.app, dep); err != nil {
		e.t.Fatal(err)
	}
	return dep
}

func TestDeleteRemovesObjectsKeysBucketRowAndRoute(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	a := e.mustCreate("doomed", 100)
	keep := e.mustCreate("keeper", 100)
	l1, l2 := e.mustLink(a.ID, "S3_"), e.mustLink(keep.ID, "OTHER_S3_")
	c := e.client(l1.GarageKeyID.String, e.linkSecret(l1))
	for i := 0; i < 5; i++ {
		if err := e.put(c, a.S3Name.String, "f/"+string(rune('a'+i)), 10); err != nil {
			t.Fatal(err)
		}
	}
	// The panel marks it deleting (typed name, owner); only the owner may run the job.
	if _, err := e.pool.Exec(ctx, `UPDATE buckets SET status = 'deleting' WHERE id = $1`, a.ID); err != nil {
		t.Fatal(err)
	}
	for name, who := range map[string]uuid.UUID{"developer": e.dev, "admin": e.adm, "viewer": e.viewer} {
		if err := e.runCrate(contracts.JobCrateDelete, a.ID, who); err == nil || !queue.IsPermanent(err) {
			t.Fatalf("%s delete: %v", name, err)
		}
	}
	if err := e.runCrate(contracts.JobCrateDelete, a.ID, e.owner); err != nil {
		t.Fatalf("owner delete: %v", err)
	}
	if _, err := e.q.GetBucket(ctx, a.ID); err == nil {
		t.Fatal("the row is still there")
	}
	if _, err := e.admin.GetBucketByAlias(ctx, a.S3Name.String); !garage.IsNotFound(err) {
		t.Fatalf("the Garage bucket is still there: %v", err)
	}
	for _, id := range []string{l1.GarageKeyID.String, a.GarageKeyID.String} {
		if _, err := e.admin.GetKey(ctx, id, false); !garage.IsNotFound(err) {
			t.Fatalf("key %s survived", id)
		}
	}
	if _, err := e.q.GetBucketLink(ctx, l1.ID); err == nil {
		t.Fatal("the link row survived")
	}
	// The other crate and its link are untouched, and its route file stays.
	if _, err := e.admin.GetKey(ctx, l2.GarageKeyID.String, false); err != nil {
		t.Fatalf("an unrelated key was deleted: %v", err)
	}
	if _, ok := e.s3yml(); !ok {
		t.Fatal("s3.yml must stay while a crate is ready")
	}
	// Deleting the last crate removes the route.
	if _, err := e.pool.Exec(ctx, `UPDATE buckets SET status = 'deleting' WHERE id = $1`, keep.ID); err != nil {
		t.Fatal(err)
	}
	if err := e.runCrate(contracts.JobCrateDelete, keep.ID, e.owner); err != nil {
		t.Fatal(err)
	}
	if _, ok := e.s3yml(); ok {
		t.Fatal("s3.yml must go with the last crate")
	}
	// A crate that is not marked deleting is refused.
	again := e.mustCreate("again", 100)
	if err := e.runCrate(contracts.JobCrateDelete, again.ID, e.owner); err == nil || !queue.IsPermanent(err) {
		t.Fatalf("delete of a ready crate: %v", err)
	}
	e.noSecretsInLogs()
}

func TestDeleteStopsWhenTheBucketCannotBeEmptied(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	a := e.mustCreate("stuck", 100)
	l := e.mustLink(a.ID, "S3_")
	if err := e.put(e.client(l.GarageKeyID.String, e.linkSecret(l)), a.S3Name.String, "x", 3); err != nil {
		t.Fatal(err)
	}
	_, _ = e.pool.Exec(ctx, `UPDATE buckets SET status = 'deleting' WHERE id = $1`, a.ID)
	// Lose the browse key's sealed row: objects exist but nothing can delete them.
	_, err := e.pool.Exec(ctx, `UPDATE buckets SET sealed_browse_secret = NULL WHERE id = $1`, a.ID)
	if err != nil {
		// ready_has_secrets does not apply to a deleting row, so this must work.
		t.Fatal(err)
	}
	if err := e.runCrate(contracts.JobCrateDelete, a.ID, e.owner); err == nil {
		t.Fatal("deleting a bucket that holds data and cannot be emptied must fail")
	}
	if _, err := e.q.GetBucket(ctx, a.ID); err != nil {
		t.Fatal("the row must stay so the reconcile can retry")
	}
	if _, err := e.admin.GetBucketByAlias(ctx, a.S3Name.String); err != nil {
		t.Fatalf("the bucket must stay: %v", err)
	}
}

func garageToken() secrets.Secret {
	_, _, tok := garageURLs()
	return secrets.NewSecret(tok)
}
