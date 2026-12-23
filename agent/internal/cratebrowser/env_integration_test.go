//go:build integration

package cratebrowser

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ashis05/modulo/agent/internal/config"
	"github.com/ashis05/modulo/agent/internal/cratemgr"
	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/agent/internal/deps"
	"github.com/ashis05/modulo/agent/internal/garage"
	"github.com/ashis05/modulo/agent/internal/routes"
	"github.com/ashis05/modulo/agent/internal/secrets"
	"github.com/ashis05/modulo/agent/internal/testdb"
	"github.com/ashis05/modulo/contracts"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
	"golang.org/x/crypto/nacl/box"
)

// The dev Garage of dev/compose.yml (docker compose -f dev/compose.yml up -d --wait garage).
// Every test makes its own database, its own key-name prefix and its own buckets (named
// from row ids), so tests share the one Garage without touching each other's keys.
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

type safeBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *safeBuf) Write(p []byte) (int, error) { s.mu.Lock(); defer s.mu.Unlock(); return s.b.Write(p) }
func (s *safeBuf) String() string              { s.mu.Lock(); defer s.mu.Unlock(); return s.b.String() }

// mapLocker is a per-key in-process lock (the production one is a Postgres advisory lock).
type mapLocker struct {
	mu sync.Mutex
	m  map[string]*sync.Mutex
}

func (l *mapLocker) Lock(_ context.Context, key string) (func(), error) {
	l.mu.Lock()
	if l.m == nil {
		l.m = map[string]*sync.Mutex{}
	}
	m := l.m[key]
	if m == nil {
		m = &sync.Mutex{}
		l.m[key] = m
	}
	l.mu.Unlock()
	m.Lock()
	return m.Unlock, nil
}

type env struct {
	t     *testing.T
	pool  *pgxpool.Pool
	q     *db.Queries
	svc   *cratemgr.Service
	h     *Handler
	keys  *secrets.Keypair
	logs  *safeBuf
	s3URL string
	admin *garage.Client

	project uuid.UUID
	owner   uuid.UUID
	dev     uuid.UUID
	viewer  uuid.UUID
	outside uuid.UUID // signed in, but no role in the project
}

func newEnv(t *testing.T) *env {
	t.Helper()
	pool, _ := testdb.New(t)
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
	log := slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	sealer := secrets.NewService(kp, nil, log)
	q := db.New(pool)
	w, _ := routes.NewS3Writer(t.TempDir())
	svc := &cratemgr.Service{
		Store: q, Garage: g, S3: garage.S3Dialer{Endpoint: s3URL}, Sealer: sealer, Locker: &mapLocker{}, Routes: w,
		Log:         log,
		KeyPrefix:   "modulo-t" + strings.ReplaceAll(uuid.NewString(), "-", "")[:8] + "-",
		CORSOrigins: []string{"https://panel.platform.test"}, LayoutCapacityBytes: 25 << 30,
		UploadAbortAge: 2 * time.Hour, RetireAfter: time.Hour,
	}
	if err := svc.EnsureLayout(context.Background()); err != nil {
		t.Fatal(err)
	}
	d := deps.Deps{Pool: pool, Q: q, Log: log, Secrets: sealer, Config: config.Config{GarageS3URL: s3URL}}
	h := New(d, svc)
	h.Poll = 100 * time.Millisecond
	e := &env{t: t, pool: pool, q: q, svc: svc, h: h, keys: kp, logs: logs, s3URL: s3URL, admin: g}
	e.project = testdb.Project(t, pool, "crates-b")
	for _, m := range []struct {
		dst  *uuid.UUID
		role string
	}{{&e.owner, "owner"}, {&e.dev, "developer"}, {&e.viewer, "viewer"}} {
		*m.dst = testdb.User(t, pool, false)
		testdb.Member(t, pool, e.project, *m.dst, m.role)
	}
	e.outside = testdb.User(t, pool, false)
	t.Cleanup(e.cleanupGarage)
	return e
}

// cleanupGarage deletes this test's crates (the real delete job) and any key left.
func (e *env) cleanupGarage() {
	ctx := context.Background()
	rows, _ := e.q.ListBucketsForReconcile(ctx)
	for _, b := range rows {
		_, _ = e.pool.Exec(ctx, `UPDATE buckets SET status = 'deleting' WHERE id = $1`, b.ID)
		payload, _ := json.Marshal(contracts.CratePayload{CrateID: b.ID.String()})
		_ = e.svc.Handlers(contracts.JobCrateDelete)(ctx, db.Job{
			Type: string(contracts.JobCrateDelete), Payload: payload, CreatedAt: time.Now(),
			ProjectID: uuid.NullUUID{UUID: e.project, Valid: true}, RequestedBy: uuid.NullUUID{UUID: e.owner, Valid: true},
		})
	}
	if keys, err := e.admin.ListKeys(ctx); err == nil {
		for _, k := range keys {
			if strings.HasPrefix(k.Name, e.svc.KeyPrefix) {
				_ = e.admin.DeleteKey(ctx, k.ID)
			}
		}
	}
}

// crate creates a ready crate with the real crate_create job.
func (e *env) crate(slug string, quotaMB int) db.Bucket {
	e.t.Helper()
	var id uuid.UUID
	if err := e.pool.QueryRow(context.Background(),
		`INSERT INTO buckets (project_id, slug, quota_mb, created_by) VALUES ($1, $2, $3, $4) RETURNING id`,
		e.project, slug, quotaMB, e.dev).Scan(&id); err != nil {
		e.t.Fatal(err)
	}
	payload, _ := json.Marshal(contracts.CratePayload{CrateID: id.String()})
	err := e.svc.Handlers(contracts.JobCrateCreate)(context.Background(), db.Job{
		Type: string(contracts.JobCrateCreate), Payload: payload, CreatedAt: time.Now(),
		ProjectID: uuid.NullUUID{UUID: e.project, Valid: true}, RequestedBy: uuid.NullUUID{UUID: e.dev, Valid: true},
	})
	if err != nil {
		e.t.Fatalf("crate_create: %v", err)
	}
	b, err := e.q.GetBucket(context.Background(), id)
	if err != nil || b.Status != "ready" {
		e.t.Fatalf("crate not ready: %v %s", err, b.Status)
	}
	return b
}

// browseClient is an S3 client with the crate's browse key (to put test objects in and
// to read back what an upload left).
func (e *env) browseClient(b db.Bucket) *minio.Client {
	e.t.Helper()
	sec, err := e.h.d.Secrets.OpenSealed(b.SealedBrowseSecret, b.KeyID.String)
	if err != nil {
		e.t.Fatal(err)
	}
	c, err := minio.New(strings.TrimPrefix(e.s3URL, "http://"), &minio.Options{
		Creds: credentials.NewStaticV4(b.GarageKeyID.String, sec.Value(), ""), Region: "garage", BucketLookup: minio.BucketLookupPath,
	})
	if err != nil {
		e.t.Fatal(err)
	}
	return c
}

func (e *env) put(b db.Bucket, key, ctype, body string) {
	e.t.Helper()
	_, err := e.browseClient(b).PutObject(context.Background(), b.S3Name.String, key, strings.NewReader(body), int64(len(body)),
		minio.PutObjectOptions{ContentType: ctype})
	if err != nil {
		e.t.Fatalf("put %q: %v", key, err)
	}
}

// req is one submitted request: the key pair the panel would hold.
type req struct {
	id  uuid.UUID
	pub *[32]byte
	prv *[32]byte
	job db.Job
}

// submit plays the panel: seal the input to the agent, insert the request and the job.
func (e *env) submit(crate db.Bucket, in contracts.CrateRequestInput, user uuid.UUID) req {
	e.t.Helper()
	pub, prv, _ := box.GenerateKey(rand.Reader)
	in.ResultKey = base64.StdEncoding.EncodeToString(pub[:])
	raw, _ := json.Marshal(in)
	sealed, err := secrets.Seal(e.keys.Public(), raw)
	if err != nil {
		e.t.Fatal(err)
	}
	mode, jt := "read", "crate_read"
	if in.Op.IsWrite() {
		mode, jt = "write", "crate_write"
	}
	var id uuid.UUID
	err = e.pool.QueryRow(context.Background(),
		`INSERT INTO crate_requests (project_id, bucket_id, user_id, op, mode, sealed_input, key_id) VALUES ($1,$2,$3,$4,$5,$6,$7) RETURNING id`,
		crate.ProjectID, crate.ID, user, string(in.Op), mode, sealed, pgtype.Text{String: e.keys.KeyID, Valid: true}).Scan(&id)
	if err != nil {
		e.t.Fatal(err)
	}
	payload, _ := json.Marshal(contracts.CrateRequestPayload{RequestID: id.String()})
	var job db.Job
	err = e.pool.QueryRow(context.Background(),
		`INSERT INTO jobs (type, payload, project_id, requested_by) VALUES ($1,$2,$3,$4) RETURNING id, type, payload, project_id, requested_by`,
		jt, payload, crate.ProjectID, user).Scan(&job.ID, &job.Type, &job.Payload, &job.ProjectID, &job.RequestedBy)
	if err != nil {
		e.t.Fatal(err)
	}
	return req{id: id, pub: pub, prv: prv, job: job}
}

func (e *env) run(r req) {
	e.t.Helper()
	var err error
	if r.job.Type == string(contracts.JobCrateWrite) {
		err = e.h.Write(context.Background(), r.job)
	} else {
		err = e.h.Read(context.Background(), r.job)
	}
	if err != nil {
		e.t.Fatalf("handler: %v", err)
	}
}

func (e *env) row(id uuid.UUID) db.CrateRequest {
	r, err := e.q.GetCrateRequest(context.Background(), id)
	if err != nil {
		e.t.Fatal(err)
	}
	return r
}

// result opens the sealed answer with the request's own key.
func (e *env) result(r req) (contracts.CrateResultBody, bool) {
	var sealed []byte
	err := e.pool.QueryRow(context.Background(), `SELECT sealed_body FROM crate_results WHERE request_id=$1`, r.id).Scan(&sealed)
	if err != nil {
		return contracts.CrateResultBody{}, false
	}
	plain, ok := box.OpenAnonymous(nil, sealed, r.pub, r.prv)
	if !ok {
		return contracts.CrateResultBody{}, false
	}
	var b contracts.CrateResultBody
	_ = json.Unmarshal(plain, &b)
	return b, true
}

// do submits, runs and returns the finished row and its body.
func (e *env) do(crate db.Bucket, in contracts.CrateRequestInput, user uuid.UUID) (db.CrateRequest, contracts.CrateResultBody) {
	e.t.Helper()
	r := e.submit(crate, in, user)
	e.run(r)
	row := e.row(r.id)
	body, _ := e.result(r)
	return row, body
}

// ok runs a request that must succeed.
func (e *env) ok(crate db.Bucket, in contracts.CrateRequestInput) contracts.CrateResultBody {
	e.t.Helper()
	row, body := e.do(crate, in, e.dev)
	if row.Status != "done" || row.ErrorCode.Valid || row.SealedInput != nil {
		e.t.Fatalf("%s: status %s code %q", in.Op, row.Status, row.ErrorCode.String)
	}
	return body
}

// refusedWith runs a request that must end with this code and status.
func (e *env) refusedWith(crate db.Bucket, in contracts.CrateRequestInput, user uuid.UUID, status, code string) contracts.CrateResultBody {
	e.t.Helper()
	row, body := e.do(crate, in, user)
	if row.Status != status || row.ErrorCode.String != code {
		e.t.Fatalf("%s: want %s/%s, got %s/%q", in.Op, status, code, row.Status, row.ErrorCode.String)
	}
	if body.URL != "" || len(body.URLs) > 0 {
		e.t.Fatalf("%s: a refusal carried a URL", in.Op)
	}
	return body
}

// fetch calls a presigned URL the way a browser would reach it through Traefik: the URL's
// host (s3.<base domain>) is the Host header, the connection goes to the dev Garage.
func (e *env) fetch(method, raw string, body io.Reader) (*http.Response, []byte) {
	e.t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		e.t.Fatal(err)
	}
	if u.Scheme != "https" || u.Host != "s3."+testdb.BaseDomain {
		e.t.Fatalf("presigned URL is for the wrong origin: %s://%s", u.Scheme, u.Host)
	}
	host := u.Host
	u.Scheme, u.Host = "http", strings.TrimPrefix(e.s3URL, "http://")
	rq, err := http.NewRequest(method, u.String(), body)
	if err != nil {
		e.t.Fatal(err)
	}
	rq.Host = host
	resp, err := http.DefaultClient.Do(rq)
	if err != nil {
		e.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp, b
}

// noSecretsInLogs fails if a crate's key id or browse secret, the admin token, a
// presigned signature or the sealed box reached the log.
func (e *env) noSecretsInLogs() {
	e.t.Helper()
	log := e.logs.String()
	rows, _ := e.q.ListBucketsForReconcile(context.Background())
	for _, b := range rows {
		if b.GarageKeyID.Valid && strings.Contains(log, b.GarageKeyID.String) {
			e.t.Fatalf("a key id reached the log:\n%s", log)
		}
		if s, err := e.h.d.Secrets.OpenSealed(b.SealedBrowseSecret, b.KeyID.String); err == nil && strings.Contains(log, s.Value()) {
			e.t.Fatalf("a secret reached the log:\n%s", log)
		}
	}
	for _, bad := range []string{"modulo-dev-garage-admin-token", "X-Amz-Signature", "X-Amz-Credential"} {
		if strings.Contains(log, bad) {
			e.t.Fatalf("%q reached the log", bad)
		}
	}
}
