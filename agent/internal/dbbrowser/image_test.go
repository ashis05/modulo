package dbbrowser

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ashis05/modulo/agent/internal/config"
	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/agent/internal/deps"
	"github.com/ashis05/modulo/agent/internal/dockerx"
	"github.com/ashis05/modulo/agent/internal/secrets"
	"github.com/ashis05/modulo/contracts"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
)

const unitImage = "example.test/modulo-dbq@sha256:0000000000000000000000000000000000000000000000000000000000000000"

type imgEnv struct {
	h    *Handler
	fake *dockerx.Fake
	logs *bytes.Buffer
	row  db.Database
}

func newImgEnv(t *testing.T) *imgEnv {
	t.Helper()
	k, err := secrets.LoadOrCreate(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	logs := &bytes.Buffer{}
	log := slog.New(slog.NewTextHandler(logs, nil))
	fake := &dockerx.Fake{}
	sec := secrets.NewService(k, nil, log)
	d := deps.Deps{Log: log, Docker: fake, Secrets: sec, Config: config.Config{DBQImage: unitImage}}
	rw, keyID, err := sec.SealOwn([]byte("rw-secret-pw"))
	if err != nil {
		t.Fatal(err)
	}
	h := New(d)
	h.Poll = time.Hour // the cancel poll needs a database; these tests have none
	return &imgEnv{h: h, fake: fake, logs: logs, row: db.Database{
		ID: uuid.New(), Slug: "main-pg", Kind: "postgres", SealedRwPassword: rw, SealedRoPassword: rw,
		KeyID: pgtype.Text{String: keyID, Valid: true},
	}}
}

func (e *imgEnv) run(in contracts.DbRequestInput) outcome {
	return e.h.runHelper(context.Background(), dbRequestFor(uuid.New(), uuid.New()), e.row, in)
}

var (
	writeIn = contracts.DbRequestInput{Op: contracts.DbOpPgExec, SQL: "insert into t values (1)"}
	readIn  = contracts.DbRequestInput{Op: contracts.DbOpPgQuery, SQL: "select 1"}
)

const unitOK = `{"t":"head","columns":[{"name":"n","type":"int4"}]}
{"t":"foot","row_count":0,"command":"SELECT 0","ms":1}
`

func TestPresentImageIsNotPulled(t *testing.T) {
	e := newImgEnv(t)
	e.fake.Images = map[string]bool{unitImage: true}
	e.fake.OneShotFunc = func(dockerx.FakeOneShot) ([]byte, int, error) { return []byte(unitOK), 0, nil }
	if oc := e.run(readIn); oc.status != "done" {
		t.Fatalf("%+v", oc)
	}
	if len(e.fake.Pulled) != 0 {
		t.Fatalf("pulled %v although the image is local", e.fake.Pulled)
	}
}

func TestMissingImageIsPulledThenRuns(t *testing.T) {
	e := newImgEnv(t)
	e.fake.OneShotFunc = func(dockerx.FakeOneShot) ([]byte, int, error) { return []byte(unitOK), 0, nil }
	if oc := e.run(writeIn); oc.status != "done" {
		t.Fatalf("%+v", oc)
	}
	if len(e.fake.Pulled) != 1 || e.fake.Pulled[0] != unitImage || len(e.fake.OneShotCalls) != 1 {
		t.Fatalf("pulled %v, ran %d", e.fake.Pulled, len(e.fake.OneShotCalls))
	}
}

func TestPullFailureIsANotAppliedWriteAndIsLogged(t *testing.T) {
	for _, in := range []contracts.DbRequestInput{writeIn, readIn} {
		e := newImgEnv(t)
		e.fake.Fail = map[string]error{"PullImage": errors.New("pull access denied for modulo-dbq")}
		oc := e.run(in)
		if oc.status != "refused" || oc.code != codeNotConfigured || oc.body == nil || oc.body.Error == nil {
			t.Fatalf("%s: %+v", in.Op, oc)
		}
		if len(e.fake.OneShotCalls) != 0 {
			t.Fatal("the helper must not run without its image")
		}
		if !strings.Contains(e.logs.String(), "pull access denied") {
			t.Fatalf("the docker error is not logged: %s", e.logs.String())
		}
	}
}

func TestStartFailureOfAWriteStaysInterrupted(t *testing.T) {
	e := newImgEnv(t)
	e.fake.Images = map[string]bool{unitImage: true}
	e.fake.OneShotFunc = func(dockerx.FakeOneShot) ([]byte, int, error) {
		return nil, 0, errors.New("start modulo-dbq: oci runtime error")
	}
	oc := e.run(writeIn)
	if oc.status != "failed" || oc.code != contracts.DbErrInterrupted {
		t.Fatalf("%+v", oc)
	}
	if !strings.Contains(e.logs.String(), "oci runtime error") {
		t.Fatalf("the docker error is not logged: %s", e.logs.String())
	}
}

func TestCreateOrAttachFailureMeansNothingRan(t *testing.T) {
	e := newImgEnv(t)
	e.fake.Images = map[string]bool{unitImage: true}
	e.fake.OneShotFunc = func(dockerx.FakeOneShot) ([]byte, int, error) {
		return nil, 0, fmt.Errorf("%w: create: no such network", dockerx.ErrOneShotNotStarted)
	}
	oc := e.run(writeIn)
	if oc.status != "refused" || oc.code != contracts.DbErrUnreachable || oc.body == nil {
		t.Fatalf("%+v", oc)
	}
}

func TestDockerErrorInTheLogNeverCarriesThePassword(t *testing.T) {
	e := newImgEnv(t)
	e.fake.Images = map[string]bool{unitImage: true}
	e.fake.OneShotFunc = func(dockerx.FakeOneShot) ([]byte, int, error) {
		return nil, 0, errors.New("boom rw-secret-pw boom")
	}
	e.run(writeIn)
	if strings.Contains(e.logs.String(), "rw-secret-pw") || !strings.Contains(e.logs.String(), "boom") {
		t.Fatalf("log: %s", e.logs.String())
	}
}

// slowPull is a Fake whose PullImage waits for release.
type slowPull struct {
	*dockerx.Fake
	release chan struct{}
	pulls   atomic.Int32
}

func (s *slowPull) PullImage(ctx context.Context, ref string, a dockerx.PullAuth) error {
	s.pulls.Add(1)
	select {
	case <-s.release:
	case <-ctx.Done():
		return ctx.Err()
	}
	return s.Fake.PullImage(ctx, ref, a)
}

func TestConcurrentRequestsSharePull(t *testing.T) {
	dk := &slowPull{Fake: &dockerx.Fake{}, release: make(chan struct{})}
	var wg sync.WaitGroup
	errs := make([]error, 4)
	for i := range errs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs[i] = ensureImage(context.Background(), dk, unitImage)
		}()
	}
	time.Sleep(50 * time.Millisecond)
	close(dk.release)
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if n := dk.pulls.Load(); n != 1 {
		t.Fatalf("%d pulls for 4 waiters", n)
	}
}

func TestCancelledWaiterStopsWaiting(t *testing.T) {
	dk := &slowPull{Fake: &dockerx.Fake{}, release: make(chan struct{})}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- ensureImage(ctx, dk, unitImage) }()
	time.Sleep(30 * time.Millisecond)
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("%v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("a cancelled request must stop waiting for the pull")
	}
	close(dk.release) // the pull itself carries on: a later request gets its result
	if err := ensureImage(context.Background(), dk, unitImage); err != nil {
		t.Fatal(err)
	}
}
