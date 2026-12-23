package dbmgr

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/agent/internal/dockerx"
	"github.com/ashis05/modulo/agent/internal/secrets"
	"github.com/ashis05/modulo/contracts"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

// ---- in-memory Store

type fakeStore struct {
	mu      sync.Mutex
	row     *db.Database
	admin   bool
	gate    string // sign-in gate: "" allowed, "block", "none" (no rule)
	gateErr error
	role    string
	hasRole bool
	audits  []db.InsertAuditParams
	cleared bool
	deleted bool
	// failOn makes the named Store method fail once (then clear itself).
	failOn map[string]error
	// beforeTransition runs inside TransitionDatabaseStatus, to simulate the
	// panel changing the row mid-job.
	beforeTransition func(s *fakeStore, to string)
}

func (s *fakeStore) fail(m string) error {
	if e, ok := s.failOn[m]; ok {
		delete(s.failOn, m)
		return e
	}
	return nil
}

func (s *fakeStore) GetDatabase(_ context.Context, id uuid.UUID) (db.Database, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.row == nil || s.row.ID != id {
		return db.Database{}, pgx.ErrNoRows
	}
	return *s.row, nil
}

func (s *fakeStore) CompareAndSetDatabaseSecrets(_ context.Context, a db.CompareAndSetDatabaseSecretsParams) (db.Database, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if e := s.fail("CompareAndSetDatabaseSecrets"); e != nil {
		return db.Database{}, e
	}
	if s.row.SealedPassword != nil {
		return db.Database{}, pgx.ErrNoRows
	}
	s.row.SealedPassword, s.row.SealedRoPassword, s.row.SealedRwPassword = a.SealedPassword, a.SealedRoPassword, a.SealedRwPassword
	s.row.SealedAdminPassword, s.row.KeyID, s.row.ImageRef = a.SealedAdminPassword, a.KeyID, a.ImageRef
	return *s.row, nil
}

func (s *fakeStore) TransitionDatabaseStatus(_ context.Context, a db.TransitionDatabaseStatusParams) (int64, error) {
	if s.beforeTransition != nil {
		s.beforeTransition(s, a.ToStatus)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if e := s.fail("TransitionDatabaseStatus"); e != nil {
		return 0, e
	}
	for _, f := range a.FromStatuses {
		if s.row.Status == f {
			// Like the SQL: a pending rotation marker survives every status change.
			if !(s.row.Error.Valid && s.row.Error.String == RotationMarker) {
				s.row.Error = a.Error
			}
			s.row.Status = a.ToStatus
			return 1, nil
		}
	}
	return 0, nil
}

func (s *fakeStore) SetDatabaseHealth(_ context.Context, a db.SetDatabaseHealthParams) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.row.Health = pgtype.Text{String: a.Health, Valid: true}
	return 1, nil
}

func (s *fakeStore) BlockDatabaseDelete(_ context.Context, a db.BlockDatabaseDeleteParams) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.row == nil || s.row.Status != string(contracts.DatabaseDeleting) {
		return 0, nil
	}
	s.row.Status = a.Status
	s.row.DeleteBlockedCode = a.DeleteBlockedCode
	return 1, nil
}

func (s *fakeStore) DeleteDatabase(_ context.Context, _ uuid.UUID) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if e := s.fail("DeleteDatabase"); e != nil {
		return 0, e
	}
	s.deleted = true
	s.row = nil
	return 1, nil
}

func (s *fakeStore) InsertAudit(_ context.Context, a db.InsertAuditParams) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.audits = append(s.audits, a)
	return nil
}

func (s *fakeStore) GetUserAccessKinds(context.Context, uuid.UUID) ([]string, error) {
	switch {
	case s.gateErr != nil:
		return nil, s.gateErr
	case s.gate == "block":
		return []string{"allow", "block"}, nil
	case s.gate == "none":
		return nil, nil
	}
	return []string{"allow"}, nil
}
func (s *fakeStore) IsPlatformAdmin(context.Context, uuid.UUID) (bool, error) { return s.admin, nil }
func (s *fakeStore) GetMembershipRole(context.Context, db.GetMembershipRoleParams) (db.GetMembershipRoleRow, error) {
	if !s.hasRole {
		return db.GetMembershipRoleRow{}, pgx.ErrNoRows
	}
	return db.GetMembershipRoleRow{Role: s.role}, nil
}
func (s *fakeStore) CountInflightDeploymentsForProject(context.Context, db.CountInflightDeploymentsForProjectParams) (int64, error) {
	return 0, nil
}
func (s *fakeStore) ClearProjectSubnet(context.Context, uuid.UUID) error {
	s.cleared = true
	return nil
}

func (s *fakeStore) SetDatabasePasswordPending(_ context.Context, a db.SetDatabasePasswordPendingParams) (db.Database, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.row.Status != "ready" || !bytes.Equal(s.row.SealedPassword, a.OldSealedPassword) {
		return db.Database{}, pgx.ErrNoRows
	}
	s.row.SealedPassword = a.NewSealedPassword
	s.row.Error = pgtype.Text{String: a.Marker, Valid: true}
	return *s.row, nil
}

func (s *fakeStore) ClearDatabaseRotationMarker(_ context.Context, a db.ClearDatabaseRotationMarkerParams) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.row.Error.Valid && s.row.Error.String == a.Marker {
		s.row.Error = pgtype.Text{}
		return 1, nil
	}
	return 0, nil
}

func (s *fakeStore) SwitchDatabaseNames(_ context.Context, a db.SwitchDatabaseNamesParams) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if e := s.fail("SwitchDatabaseNames"); e != nil {
		return 0, e
	}
	if s.row == nil || s.row.ID != a.ID || s.row.Status != "renaming" {
		return 0, nil
	}
	s.row.ContainerName = pgtype.Text{String: a.ContainerName, Valid: true}
	s.row.VolumeName = pgtype.Text{String: a.VolumeName, Valid: true}
	s.row.RolePrefix = a.RolePrefix
	s.row.Status = "ready"
	s.row.Error = pgtype.Text{}
	return 1, nil
}

func (s *fakeStore) snapshot() db.Database {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.row == nil {
		return db.Database{}
	}
	return *s.row
}

// ---- sealer, locker, redeployer, revoker

// fakeSealer "seals" by prefixing, so OpenSealed round-trips and a test can see
// that a plaintext never sits in a stored column.
type fakeSealer struct{ n int }

func (f *fakeSealer) SealOwn(p []byte) ([]byte, string, error) {
	f.n++
	return append([]byte(fmt.Sprintf("sealed%d:", f.n)), reverse(p)...), "key1", nil
}
func (f *fakeSealer) OpenSealed(b []byte, k string) (secrets.Secret, error) {
	if k != "key1" || !bytes.HasPrefix(b, []byte("sealed")) {
		return secrets.Secret{}, secrets.ErrCannotOpen
	}
	_, rest, _ := bytes.Cut(b, []byte(":"))
	return secrets.NewSecret(string(reverse(rest))), nil
}
func reverse(b []byte) []byte {
	o := make([]byte, len(b))
	for i := range b {
		o[len(b)-1-i] = b[i]
	}
	return o
}

type fakeLocker struct{ held int }

func (l *fakeLocker) Lock(context.Context, string) (func(), error) {
	l.held++
	return func() { l.held-- }, nil
}

type fakeRedeployer struct {
	targets []RedeployTarget
	queued  []RedeployTarget
	by      []uuid.UUID
}

func (r *fakeRedeployer) RedeployTargets(context.Context, uuid.UUID) ([]RedeployTarget, error) {
	var out []RedeployTarget
	for _, t := range r.targets {
		dup := false
		for _, q := range r.queued {
			dup = dup || q.AppID == t.AppID
		}
		if !dup {
			out = append(out, t)
		}
	}
	return out, nil
}
func (r *fakeRedeployer) QueueRedeploy(_ context.Context, t RedeployTarget, by uuid.UUID) error {
	r.queued, r.by = append(r.queued, t), append(r.by, by)
	return nil
}

type fakeRevoker struct{ calls []string }

func (r *fakeRevoker) RevokeAllForDatabase(_ context.Context, id string) error {
	r.calls = append(r.calls, id)
	return nil
}

// ---- fixture

type fixture struct {
	t     *testing.T
	st    *fakeStore
	dk    *dockerx.Fake
	svc   *Service
	rd    *fakeRedeployer
	rev   *fakeRevoker
	user  uuid.UUID
	row   db.Database
	seals *fakeSealer
}

// newFixture makes a database row in status 'creating' and a service over fakes.
func newFixture(t *testing.T, kind, version string) *fixture {
	t.Helper()
	id := uuid.New()
	short := strings.ReplaceAll(id.String(), "-", "")[24:]
	row := db.Database{
		ID: id, ProjectID: uuid.New(), Slug: "main-db", Kind: kind, Version: version, Status: "creating",
		ContainerName: pgtype.Text{String: "acme-db-" + short, Valid: true},
		VolumeName:    pgtype.Text{String: "acme-dbdata-" + short, Valid: true},
		CreatedVia:    "panel",
	}
	d := contracts.DatabaseDefaultsFor(contracts.DatabaseKind(kind))
	row.MemoryMb, row.CpuMillis, row.DiskQuotaMb = int32(d.MemoryMB), int32(d.CPUMillis), int32(d.DiskQuotaMB)
	st := &fakeStore{row: &row, hasRole: true, role: "owner", failOn: map[string]error{}}
	dk := &dockerx.Fake{ExecFunc: fakeExecReplies}
	rd := &fakeRedeployer{}
	rev := &fakeRevoker{}
	seals := &fakeSealer{}
	svc := &Service{
		Store: st, Docker: dk, Sealer: seals, Locker: &fakeLocker{}, Redeployer: rd, Revoker: rev,
		AssignSubnet: func(context.Context, uuid.UUID) (int, error) { return 7, nil },
		Traefik:      "modulo-traefik", HealthTimeout: 30 * time.Millisecond, PollEvery: time.Millisecond,
	}
	return &fixture{t: t, st: st, dk: dk, svc: svc, rd: rd, rev: rev, user: uuid.New(), row: row, seals: seals}
}

func (f *fixture) job(typ contracts.JobType) db.Job {
	p, _ := json.Marshal(contracts.DatabasePayload{DatabaseID: f.row.ID.String()})
	return db.Job{
		ID: 1, Type: string(typ), Payload: p,
		ProjectID:   uuid.NullUUID{UUID: f.row.ProjectID, Valid: true},
		RequestedBy: uuid.NullUUID{UUID: f.user, Valid: true},
	}
}

func (f *fixture) systemJob(typ contracts.JobType) db.Job {
	j := f.job(typ)
	j.RequestedBy = uuid.NullUUID{}
	return j
}

// passwords returns every plaintext password currently sealed in the row.
func (f *fixture) passwords() []string {
	r := f.st.snapshot()
	var out []string
	for _, b := range [][]byte{r.SealedPassword, r.SealedRoPassword, r.SealedRwPassword, r.SealedAdminPassword} {
		if b != nil {
			s, err := f.seals.OpenSealed(b, "key1")
			if err != nil {
				f.t.Fatal(err)
			}
			out = append(out, s.Value())
		}
	}
	return out
}

// assertNoSecretInArgvOrEnv: stdin may hold a password, nothing else may.
func (f *fixture) assertNoSecretInArgvOrEnv() {
	f.t.Helper()
	pws := f.passwords()
	for _, e := range f.dk.ExecCalls {
		all := strings.Join(e.Cmd, " ")
		for _, kv := range e.Env {
			if !strings.HasPrefix(kv, "REDISCLI_AUTH=") {
				all += " " + kv
			}
		}
		for _, p := range pws {
			if strings.Contains(all, p) {
				f.t.Fatalf("a password is in the argv or env of an exec: %v", e.Cmd)
			}
		}
	}
	for _, s := range f.dk.Specs {
		for _, p := range pws {
			if strings.Contains(strings.Join(s.Env, " "), p) || strings.Contains(strings.Join(s.Cmd, " "), p) {
				f.t.Fatal("a plaintext password is in a container spec")
			}
		}
	}
}

func (f *fixture) requireStatus(want string) {
	f.t.Helper()
	if got := f.st.snapshot().Status; got != want {
		f.t.Fatalf("status = %q, want %q (error %q)", got, want, f.st.snapshot().Error.String)
	}
}

func (f *fixture) count(method string) int { return len(f.dk.CallsTo(method)) }

// fakeExecReplies answers like a healthy database container: redis-cli prints
// the reply each admin command gets (the agent refuses any other reply), and
// everything else prints PONG.
func fakeExecReplies(c dockerx.FakeExec) (int, string, error) {
	if len(c.Cmd) == 0 || c.Cmd[0] != "redis-cli" || c.Stdin == "" {
		return 0, "PONG\n", nil
	}
	var out strings.Builder
	for _, l := range strings.Split(c.Stdin, "\n") {
		f := strings.Fields(strings.ToUpper(l))
		switch {
		case len(f) == 0:
		case f[0] == "PING":
			out.WriteString("PONG\n")
		case len(f) > 1 && f[0] == "ACL" && f[1] == "SETUSER":
			out.WriteString("OK\n")
		case len(f) > 1 && f[0] == "ACL" && f[1] == "LIST":
			out.WriteString("user default on nopass ~* +@all\nuser app on #aa ~* +@all\nuser modulo_admin on #bb ~* +@all\n")
		default:
			out.WriteString("0\n")
		}
	}
	return 0, out.String(), nil
}
