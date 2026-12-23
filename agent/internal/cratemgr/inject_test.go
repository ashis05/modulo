package cratemgr

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/agent/internal/deploy"
	"github.com/ashis05/modulo/agent/internal/secrets"
	"github.com/ashis05/modulo/contracts"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
)

type stubStore struct {
	rows []db.ListBucketLinksForAppRow
	base string
	// after n reads, the rows are replaced by next (a link that became ready).
	reads int
	flip  int
	next  []db.ListBucketLinksForAppRow
}

func (s *stubStore) ListBucketLinksForApp(context.Context, uuid.UUID) ([]db.ListBucketLinksForAppRow, error) {
	s.reads++
	if s.flip > 0 && s.reads > s.flip {
		return s.next, nil
	}
	return s.rows, nil
}
func (s *stubStore) GetPlatformBaseDomain(context.Context) (string, error) { return s.base, nil }

type revSealer struct{}

func (revSealer) OpenSealed(b []byte, k string) (secrets.Secret, error) {
	if k != "k1" {
		return secrets.Secret{}, secrets.ErrCannotOpen
	}
	return secrets.NewSecret(strings.TrimPrefix(string(b), "sealed:")), nil
}

const (
	testKeyID  = "GK0123456789abcdef01234567"
	testSecret = "00112233445566778899aabbccddeeff00112233445566778899aabbccddeeff"
)

func linkRow(slug, prefix, link, bucket string) db.ListBucketLinksForAppRow {
	return db.ListBucketLinksForAppRow{
		LinkID: uuid.New(), EnvPrefix: prefix, LinkStatus: link, BucketStatus: bucket, Slug: slug,
		GarageKeyID: pgtype.Text{String: testKeyID, Valid: true}, KeyID: pgtype.Text{String: "k1", Valid: true},
		SealedSecret: []byte("sealed:" + testSecret), S3Name: pgtype.Text{String: slug + "-1234abcd", Valid: true},
	}
}

func TestOverlayNamesValuesAndRedaction(t *testing.T) {
	st := &stubStore{base: "platform.test", rows: []db.ListBucketLinksForAppRow{
		linkRow("uploads", "S3_", "ready", "ready"),
		linkRow("exports", "EXPORTS_S3_", "ready", "ready"),
	}}
	env, sec, err := overlay(context.Background(), st, revSealer{}, nil, time.Millisecond, time.Second, uuid.New())
	if err != nil {
		t.Fatal(err)
	}
	if len(env) != 12 {
		t.Fatalf("want twelve variables, got %d: %v", len(env), env)
	}
	for _, prefix := range []string{"S3_", "EXPORTS_S3_"} {
		for _, name := range contracts.CrateEnvNames(prefix) {
			if _, ok := env[name]; !ok {
				t.Errorf("%s missing", name)
			}
		}
		if env[prefix+"ENDPOINT"] != "https://s3.platform.test" || env[prefix+"REGION"] != "garage" ||
			env[prefix+"FORCE_PATH_STYLE"] != "true" || env[prefix+"ACCESS_KEY_ID"] != testKeyID ||
			env[prefix+"SECRET_ACCESS_KEY"] != testSecret {
			t.Errorf("%s values: %v", prefix, env)
		}
	}
	if env["S3_BUCKET"] != "uploads-1234abcd" || env["EXPORTS_S3_BUCKET"] != "exports-1234abcd" {
		t.Errorf("bucket names: %v", env)
	}
	// Every key id and every secret is returned for redaction.
	for _, want := range []string{testKeyID, testSecret} {
		found := false
		for _, s := range sec {
			found = found || s == want
		}
		if !found {
			t.Errorf("%q is not in the redaction list", want)
		}
	}
}

func TestOverlayNoLinksIsFree(t *testing.T) {
	st := &stubStore{base: "platform.test"}
	env, sec, err := overlay(context.Background(), st, revSealer{}, nil, time.Millisecond, time.Second, uuid.New())
	if env != nil || sec != nil || err != nil || st.reads != 1 {
		t.Fatalf("%v %v %v reads=%d", env, sec, err, st.reads)
	}
}

func TestOverlayWaitsForAPendingLink(t *testing.T) {
	pending := linkRow("uploads", "S3_", "pending", "ready")
	ready := pending
	ready.LinkStatus = "ready"
	st := &stubStore{base: "platform.test", rows: []db.ListBucketLinksForAppRow{pending}, flip: 2, next: []db.ListBucketLinksForAppRow{ready}}
	env, _, err := overlay(context.Background(), st, revSealer{}, nil, time.Millisecond, 5*time.Second, uuid.New())
	if err != nil || env["S3_SECRET_ACCESS_KEY"] != testSecret {
		t.Fatalf("%v %v", env, err)
	}
}

func TestOverlayPendingPastTheDeadlineFailsByName(t *testing.T) {
	st := &stubStore{base: "platform.test", rows: []db.ListBucketLinksForAppRow{linkRow("uploads", "S3_", "pending", "creating")}}
	_, _, err := overlay(context.Background(), st, revSealer{}, nil, time.Millisecond, 20*time.Millisecond, uuid.New())
	var cnr *deploy.CrateNotReadyError
	if !errors.As(err, &cnr) || cnr.Slug != "uploads" {
		t.Fatalf("err = %v", err)
	}
	for _, bad := range []string{testKeyID, testSecret, "platform.test"} {
		if strings.Contains(err.Error(), bad) {
			t.Fatalf("the error shows %q: %v", bad, err)
		}
	}
}

func TestOverlayCrateInErrorOrDeletingFailsAtOnce(t *testing.T) {
	for _, bs := range []string{"error", "deleting"} {
		st := &stubStore{base: "platform.test", rows: []db.ListBucketLinksForAppRow{linkRow("uploads", "S3_", "ready", bs)}}
		start := time.Now()
		_, _, err := overlay(context.Background(), st, revSealer{}, nil, time.Second, 10*time.Second, uuid.New())
		var cnr *deploy.CrateNotReadyError
		if !errors.As(err, &cnr) || time.Since(start) > time.Second {
			t.Fatalf("%s: %v after %v", bs, err, time.Since(start))
		}
	}
}

func TestOverlaySkipsRevokingAndFailedLinksByNameOnly(t *testing.T) {
	st := &stubStore{base: "platform.test", rows: []db.ListBucketLinksForAppRow{
		linkRow("gone", "GONE_S3_", "revoking", "ready"),
		linkRow("bad", "BAD_S3_", "failed", "ready"),
		linkRow("uploads", "S3_", "ready", "ready"),
	}}
	var logs bytes.Buffer
	log := slog.New(slog.NewTextHandler(&logs, nil))
	env, _, err := overlay(context.Background(), st, revSealer{}, log, time.Millisecond, time.Second, uuid.New())
	if err != nil {
		t.Fatal(err)
	}
	for k := range env {
		if strings.HasPrefix(k, "GONE_") || strings.HasPrefix(k, "BAD_") {
			t.Errorf("%s was injected", k)
		}
	}
	if !strings.Contains(logs.String(), "gone") || !strings.Contains(logs.String(), "bad") {
		t.Errorf("skipped links are not noted: %s", logs.String())
	}
	for _, bad := range []string{testKeyID, testSecret, "https://"} {
		if strings.Contains(logs.String(), bad) {
			t.Errorf("the log shows %q", bad)
		}
	}
}

func TestOverlayAllSkippedGivesNothing(t *testing.T) {
	st := &stubStore{base: "platform.test", rows: []db.ListBucketLinksForAppRow{linkRow("gone", "S3_", "revoking", "ready")}}
	env, sec, err := overlay(context.Background(), st, revSealer{}, nil, time.Millisecond, time.Second, uuid.New())
	if env != nil || sec != nil || err != nil {
		t.Fatalf("%v %v %v", env, sec, err)
	}
}

func TestOverlayUnopenableKeyFailsWithoutText(t *testing.T) {
	row := linkRow("uploads", "S3_", "ready", "ready")
	row.KeyID = pgtype.Text{String: "other-agent-key", Valid: true}
	st := &stubStore{base: "platform.test", rows: []db.ListBucketLinksForAppRow{row}}
	_, _, err := overlay(context.Background(), st, revSealer{}, nil, time.Millisecond, time.Second, uuid.New())
	var cnr *deploy.CrateNotReadyError
	if !errors.As(err, &cnr) || strings.Contains(fmt.Sprint(err), testSecret) {
		t.Fatalf("err = %v", err)
	}
}
