package backup

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/agent/internal/secrets"
	"github.com/ashis05/modulo/contracts"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

const (
	secretKeyText = "SUPER-SECRET-KEY-do-not-leak-0123456789"
	accessKeyText = "AKIA-ACCESS-ID-0123"
)

type fakeTargets struct {
	row db.GetBackupTargetRow
	err error
}

func (f fakeTargets) GetBackupTarget(context.Context, uuid.UUID) (db.GetBackupTargetRow, error) {
	return f.row, f.err
}

func goodRow(t *testing.T) db.GetBackupTargetRow {
	t.Helper()
	return db.GetBackupTargetRow{
		ProjectID: uuid.New(), Endpoint: "https://acct.r2.cloudflarestorage.com", Bucket: "my-backups",
		Region: "auto", Prefix: "modulo/", SealedCredentials: []byte("sealed"), KeyID: "k1",
		AgeRecipient: newKey(t).Recipient().String(), ConfigRev: 3,
	}
}

func openJSON(json string) Opener {
	return func([]byte, string) (secrets.Secret, error) { return secrets.NewSecret(json), nil }
}

func TestLoadTarget(t *testing.T) {
	ctx := context.Background()
	creds := `{"access_key_id":"` + accessKeyText + `","secret_access_key":"` + secretKeyText + `"}`

	t.Run("works", func(t *testing.T) {
		tg, loaded, err := LoadTarget(ctx, fakeTargets{row: goodRow(t)}, openJSON(creds), Net{}, uuid.New())
		if err != nil || tg == nil || tg.Store == nil || tg.Recipient == nil || !loaded.Found || loaded.Row.ConfigRev != 3 {
			t.Fatalf("%+v %+v %v", tg, loaded, err)
		}
		tg.Close()
		if tg.Store != nil {
			t.Fatal("Close must drop the client")
		}
	})
	for _, tc := range []struct {
		name string
		st   fakeTargets
		open Opener
		code string
		row  bool // the row is still reported so a result can be recorded
	}{
		{"no row", fakeTargets{err: pgx.ErrNoRows}, openJSON(creds), contracts.BackupErrNotConfigured, false},
		{"sealed credentials do not open", fakeTargets{row: goodRow(t)},
			func([]byte, string) (secrets.Secret, error) { return secrets.Secret{}, secrets.ErrWrongKey },
			contracts.BackupErrCredentialsUnreadable, true},
		{"credentials are not json", fakeTargets{row: goodRow(t)}, openJSON("not json " + secretKeyText), contracts.BackupErrCredentialsUnreadable, true},
		{"credentials miss the secret", fakeTargets{row: goodRow(t)}, openJSON(`{"access_key_id":"` + accessKeyText + `"}`), contracts.BackupErrCredentialsUnreadable, true},
		{"bad recipient", fakeTargets{row: func() db.GetBackupTargetRow { r := goodRow(t); r.AgeRecipient = "age1nope"; return r }()}, openJSON(creds), contracts.BackupErrRecipientInvalid, true},
		{"plain http endpoint", fakeTargets{row: func() db.GetBackupTargetRow { r := goodRow(t); r.Endpoint = "http://example.com"; return r }()}, openJSON(creds), contracts.BackupErrNotConfigured, true},
		{"endpoint with userinfo", fakeTargets{row: func() db.GetBackupTargetRow {
			r := goodRow(t)
			r.Endpoint = "https://user:" + secretKeyText + "@example.com"
			return r
		}()}, openJSON(creds), contracts.BackupErrNotConfigured, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tg, loaded, err := LoadTarget(ctx, tc.st, tc.open, Net{}, uuid.New())
			if tg != nil || err == nil || CodeOf(err) != tc.code {
				t.Fatalf("target %v err %v code %q, want %q", tg, err, CodeOf(err), tc.code)
			}
			if loaded.Found != tc.row {
				t.Fatalf("Found = %v", loaded.Found)
			}
			for _, secret := range []string{secretKeyText, accessKeyText, "sealed"} {
				if strings.Contains(err.Error(), secret) {
					t.Fatalf("the error leaks %q: %v", secret, err)
				}
			}
		})
	}
	t.Run("a database error carries no row data", func(t *testing.T) {
		_, _, err := LoadTarget(ctx, fakeTargets{err: errors.New("pq: " + secretKeyText)}, openJSON(creds), Net{}, uuid.New())
		if err == nil || strings.Contains(err.Error(), secretKeyText) {
			t.Fatalf("err = %v", err)
		}
	})
}

func TestParseCredentialsZeroesItsInput(t *testing.T) {
	buf := []byte(`{"access_key_id":"` + accessKeyText + `","secret_access_key":"` + secretKeyText + `"}`)
	c, err := parseCredentials(buf)
	if err != nil || c.AccessKeyID != accessKeyText || c.SecretAccessKey != secretKeyText {
		t.Fatalf("%+v %v", c, err)
	}
	for i, b := range buf {
		if b != 0 {
			t.Fatalf("byte %d of the input is not zeroed", i)
		}
	}
	bad := []byte(`{"access_key_id":"` + accessKeyText + `",`)
	if _, err := parseCredentials(bad); err == nil || strings.Contains(err.Error(), accessKeyText) {
		t.Fatalf("err = %v", err)
	}
	for _, b := range bad {
		if b != 0 {
			t.Fatal("a failed parse must zero its input too")
		}
	}
}

func TestNewStoreRefusesBadEndpoints(t *testing.T) {
	for _, ep := range []string{"", "http://x.example", "ftp://x", "https://", "https://u:p@x.example", "https://x.example/path", "https://x.example?q=1", "x.example", "https://x.example#f"} {
		_, err := NewStore(S3Config{Endpoint: ep, Bucket: "b", AccessKeyID: "a", SecretAccessKey: "s"})
		if CodeOf(err) != contracts.BackupErrNotConfigured {
			t.Errorf("endpoint %q: code %q", ep, CodeOf(err))
		}
	}
	if _, err := NewStore(S3Config{Endpoint: "https://x.example", Bucket: "b", AccessKeyID: "a", SecretAccessKey: "s"}); err != nil {
		t.Fatal(err)
	}
	if _, err := NewStore(S3Config{Endpoint: "https://x.example", Bucket: "b", AccessKeyID: "", SecretAccessKey: "s"}); err == nil {
		t.Fatal("missing access key must be refused")
	}
}
