//go:build integration

package cratemgr

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/agent/internal/garage"
	"github.com/ashis05/modulo/agent/internal/keylock"
	"github.com/ashis05/modulo/agent/internal/routes"
	"github.com/ashis05/modulo/agent/internal/secrets"
	"github.com/ashis05/modulo/agent/internal/testdb"
	"github.com/ashis05/modulo/contracts"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
)

// The dev Garage of dev/compose.yml (docker compose -f dev/compose.yml up -d --wait garage).
// Every test makes its own database, its own key prefix and its own buckets (named from
// row ids), so tests can share the one Garage.
func garageURLs() (admin, s3, token string) {
	get := func(k, d string) string {
		if v := os.Getenv(k); v != "" {
			return v
		}
		return d
	}
	return get("GARAGE_TEST_ADMIN_URL", "http://127.0.0.1:3903"), get("GARAGE_TEST_S3_URL", "http://127.0.0.1:3900"),
		get("GARAGE_TEST_ADMIN_TOKEN", "modulo-dev-garage-admin-token")
}

const panelOrigin = "https://panel.platform.test"

type safeBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *safeBuf) Write(p []byte) (int, error) { s.mu.Lock(); defer s.mu.Unlock(); return s.b.Write(p) }
func (s *safeBuf) String() string              { s.mu.Lock(); defer s.mu.Unlock(); return s.b.String() }

type redeployed struct {
	mu      sync.Mutex
	targets []RedeployTarget
	queued  []uuid.UUID
}

func (r *redeployed) RedeployTargets(context.Context, uuid.UUID) ([]RedeployTarget, error) {
	return r.targets, nil
}
func (r *redeployed) QueueRedeploy(_ context.Context, t RedeployTarget, _ uuid.UUID) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.queued = append(r.queued, t.AppID)
	return nil
}

type env struct {
	t         *testing.T
	pool      *pgxpool.Pool
	q         *db.Queries
	svc       *Service
	admin     *garage.Client
	logs      *safeBuf
	routesDir string
	s3URL     string
	rd        *redeployed

	project uuid.UUID
	owner   uuid.UUID // project owner
	adm     uuid.UUID // project admin
	dev     uuid.UUID // developer
	viewer  uuid.UUID
	app     uuid.UUID
}

// sealCheckAdmin wraps the real client and fails the test if a key is imported before
// some row has sealed it (the id in a row's garage_key_id with its sealed secret).
type sealCheckAdmin struct {
	garage.Admin
	e *env
}

func (a sealCheckAdmin) ImportKey(ctx context.Context, name, id string, secret secrets.Secret) error {
	var n int
	err := a.e.pool.QueryRow(context.Background(), `
SELECT (SELECT count(*) FROM buckets WHERE garage_key_id = $1 AND sealed_browse_secret IS NOT NULL)
     + (SELECT count(*) FROM bucket_links WHERE garage_key_id = $1 AND sealed_secret IS NOT NULL)`, id).Scan(&n)
	if err != nil || n != 1 {
		a.e.t.Errorf("ImportKey of %s before it was sealed into a row (rows=%d, err=%v)", id, n, err)
	}
	return a.Admin.ImportKey(ctx, name, id, secret)
}

func newEnv(t *testing.T) *env {
	t.Helper()
	pool, _ := testdb.New(t)
	t.Cleanup(func() { keylock.Close(pool) })
	adminURL, s3URL, token := garageURLs()
	g, err := garage.NewClient(adminURL, secrets.NewSecret(token), &http.Client{Timeout: 20 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := g.ClusterStatus(context.Background()); err != nil {
		t.Skipf("no dev Garage (docker compose -f dev/compose.yml up -d --wait garage): %v", err)
	}
	kp, err := secrets.LoadOrCreate(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	logs := &safeBuf{}
	e := &env{t: t, pool: pool, q: db.New(pool), admin: g, logs: logs, routesDir: t.TempDir(), s3URL: s3URL, rd: &redeployed{}}
	w, _ := routes.NewS3Writer(e.routesDir)
	e.svc = &Service{
		Store: e.q, Garage: sealCheckAdmin{Admin: g, e: e}, S3: garage.S3Dialer{Endpoint: s3URL},
		Sealer: secrets.NewService(kp, nil, nil), Locker: poolLocker{pool: pool}, Routes: w, Redeployer: e.rd,
		Log:         slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
		KeyPrefix:   "modulo-t" + strings.ReplaceAll(uuid.NewString(), "-", "")[:8] + "-",
		CORSOrigins: []string{panelOrigin}, LayoutCapacityBytes: 25 << 30,
		UploadAbortAge: 2 * time.Hour, RetireAfter: time.Hour, RetireGrace: 0,
	}
	if err := e.svc.EnsureLayout(context.Background()); err != nil {
		t.Fatal(err)
	}
	e.project = testdb.Project(t, pool, "crates-p")
	for _, m := range []struct {
		dst  *uuid.UUID
		role string
	}{{&e.owner, "owner"}, {&e.adm, "admin"}, {&e.dev, "developer"}, {&e.viewer, "viewer"}} {
		*m.dst = testdb.User(t, pool, false)
		testdb.Member(t, pool, e.project, *m.dst, m.role)
	}
	testdb.Installation(t, pool, 1, 10, "acme/site")
	e.app = testdb.App(t, pool, e.project, "web", 10, "main")
	t.Cleanup(e.cleanupGarage)
	return e
}

// cleanupGarage removes this test's buckets and keys from the shared Garage. It runs
// before the database is dropped.
func (e *env) cleanupGarage() {
	ctx := context.Background()
	rows, err := e.q.ListBucketsForReconcile(ctx)
	if err != nil {
		return
	}
	var cleanID string
	for _, b := range rows {
		gb, err := e.admin.GetBucketByAlias(ctx, b.S3Name.String)
		if err != nil {
			continue
		}
		if gb.Objects > 0 {
			if cleanID == "" {
				cleanID, _, _ = newKey()
				_ = e.admin.ImportKey(ctx, e.svc.keyPrefix()+"cleanup", cleanID, secrets.NewSecret(strings.Repeat("c", 64)))
			}
			_ = e.admin.AllowBucketKey(ctx, gb.ID, cleanID, garage.Permissions{Read: true, Write: true})
			if h, err := (garage.S3Dialer{Endpoint: e.s3URL}).Open(cleanID, secrets.NewSecret(strings.Repeat("c", 64))); err == nil {
				_, _ = h.EmptyBucket(ctx, b.S3Name.String)
			}
		}
		_ = e.admin.DeleteBucket(ctx, gb.ID)
	}
	if keys, err := e.admin.ListKeys(ctx); err == nil {
		for _, k := range keys {
			if strings.HasPrefix(k.Name, e.svc.keyPrefix()) {
				_ = e.admin.DeleteKey(ctx, k.ID)
			}
		}
	}
}

// crate inserts a crate row the way the panel does (status creating).
func (e *env) crate(slug string, quotaMB int) uuid.UUID {
	e.t.Helper()
	var id uuid.UUID
	if err := e.pool.QueryRow(context.Background(),
		`INSERT INTO buckets (project_id, slug, quota_mb, created_by) VALUES ($1, $2, $3, $4) RETURNING id`,
		e.project, slug, quotaMB, e.dev).Scan(&id); err != nil {
		e.t.Fatal(err)
	}
	return id
}

// link inserts a pending link row the way the panel does.
func (e *env) link(crate uuid.UUID, prefix string) uuid.UUID {
	e.t.Helper()
	var id uuid.UUID
	if err := e.pool.QueryRow(context.Background(),
		`INSERT INTO bucket_links (bucket_id, app_id, project_id, env_prefix, created_by) VALUES ($1, $2, $3, $4, $5) RETURNING id`,
		crate, e.app, e.project, prefix, e.dev).Scan(&id); err != nil {
		e.t.Fatal(err)
	}
	return id
}

func (e *env) run(typ contracts.JobType, payload any, requester uuid.UUID) error {
	e.t.Helper()
	b, _ := json.Marshal(payload)
	job := db.Job{Type: string(typ), Payload: b, CreatedAt: time.Now(),
		ProjectID: uuid.NullUUID{UUID: e.project, Valid: true}}
	if requester != uuid.Nil {
		job.RequestedBy = uuid.NullUUID{UUID: requester, Valid: true}
	}
	return e.svc.Handlers(typ)(context.Background(), job)
}

func (e *env) runCrate(typ contracts.JobType, id, requester uuid.UUID) error {
	return e.run(typ, contracts.CratePayload{CrateID: id.String()}, requester)
}

func (e *env) runLink(typ contracts.JobType, id, requester uuid.UUID) error {
	return e.run(typ, contracts.CrateLinkPayload{LinkID: id.String()}, requester)
}

func (e *env) getCrate(id uuid.UUID) db.Bucket {
	e.t.Helper()
	b, err := e.q.GetBucket(context.Background(), id)
	if err != nil {
		e.t.Fatal(err)
	}
	return b
}

func (e *env) getLink(id uuid.UUID) db.BucketLink {
	e.t.Helper()
	l, err := e.q.GetBucketLink(context.Background(), id)
	if err != nil {
		e.t.Fatal(err)
	}
	return l
}

func (e *env) mustCreate(slug string, quotaMB int) db.Bucket {
	e.t.Helper()
	id := e.crate(slug, quotaMB)
	if err := e.runCrate(contracts.JobCrateCreate, id, e.dev); err != nil {
		e.t.Fatalf("crate_create: %v", err)
	}
	b := e.getCrate(id)
	if b.Status != "ready" {
		e.t.Fatalf("status %s (%s)", b.Status, b.Error.String)
	}
	return b
}

func (e *env) mustLink(crate uuid.UUID, prefix string) db.BucketLink {
	e.t.Helper()
	id := e.link(crate, prefix)
	if err := e.runLink(contracts.JobCrateLink, id, e.dev); err != nil {
		e.t.Fatalf("crate_link: %v", err)
	}
	l := e.getLink(id)
	if l.Status != "ready" {
		e.t.Fatalf("link status %s", l.Status)
	}
	return l
}

// linkSecret opens a link's sealed secret.
func (e *env) linkSecret(l db.BucketLink) string {
	e.t.Helper()
	s, err := e.svc.Sealer.OpenSealed(l.SealedSecret, l.KeyID.String)
	if err != nil {
		e.t.Fatal(err)
	}
	return s.Value()
}

// client is an S3 client for one key against the dev Garage.
func (e *env) client(keyID, secret string) *minio.Client {
	e.t.Helper()
	host := strings.TrimPrefix(e.s3URL, "http://")
	c, err := minio.New(host, &minio.Options{Creds: credentials.NewStaticV4(keyID, secret, ""), Region: "garage", BucketLookup: minio.BucketLookupPath})
	if err != nil {
		e.t.Fatal(err)
	}
	return c
}

func (e *env) put(c *minio.Client, bucket, key string, size int64) error {
	_, err := c.PutObject(context.Background(), bucket, key, io.LimitReader(zeros{}, size), size, minio.PutObjectOptions{})
	return err
}

type zeros struct{}

func (zeros) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = 0
	}
	return len(p), nil
}

// denied reports whether err is Garage refusing the key (403).
func denied(err error) bool {
	if err == nil {
		return false
	}
	r := minio.ToErrorResponse(err)
	return r.StatusCode == http.StatusForbidden
}

// noSecretsInLogs fails if any key id, secret or sealed box of the test's rows is in the log.
func (e *env) noSecretsInLogs() {
	e.t.Helper()
	ctx := context.Background()
	log := e.logs.String()
	var needles []string
	rows, _ := e.q.ListBucketsForReconcile(ctx)
	for _, b := range rows {
		if b.GarageKeyID.Valid {
			needles = append(needles, b.GarageKeyID.String)
		}
		if len(b.SealedBrowseSecret) > 0 {
			if s, err := e.svc.Sealer.OpenSealed(b.SealedBrowseSecret, b.KeyID.String); err == nil {
				needles = append(needles, s.Value())
			}
		}
	}
	links, _ := e.q.ListBucketLinksForReconcile(ctx)
	for _, l := range links {
		for _, id := range []string{l.GarageKeyID.String, l.RetiringKeyID.String} {
			if id != "" {
				needles = append(needles, id)
			}
		}
		if len(l.SealedSecret) > 0 {
			if s, err := e.svc.Sealer.OpenSealed(l.SealedSecret, l.KeyID.String); err == nil {
				needles = append(needles, s.Value())
			}
		}
	}
	for _, n := range needles {
		if n != "" && strings.Contains(log, n) {
			e.t.Fatalf("a key id or secret reached the log:\n%s", log)
		}
	}
	if strings.Contains(log, "modulo-dev-garage-admin-token") {
		e.t.Fatal("the admin token reached the log")
	}
}

// browseSecret opens a crate's sealed browse secret.
func (e *env) browseSecret(b db.Bucket) string {
	e.t.Helper()
	s, err := e.svc.Sealer.OpenSealed(b.SealedBrowseSecret, b.KeyID.String)
	if err != nil {
		e.t.Fatal(err)
	}
	return s.Value()
}

func (e *env) s3yml() (string, bool) {
	b, err := os.ReadFile(e.routesDir + "/s3.yml")
	return string(b), err == nil
}
