package backup

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"

	"filippo.io/age"
	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/agent/internal/secrets"
	"github.com/ashis05/modulo/contracts"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Net is the part of the S3 client's setup that only tests change.
type Net struct {
	RootCAs      *x509.CertPool
	AllowPrivate bool
}

// Opener opens a sealed value with the agent's key (secrets.Service.OpenSealed).
type Opener func(sealed []byte, keyID string) (secrets.Secret, error)

// TargetStore is the part of the database LoadTarget reads.
type TargetStore interface {
	GetBackupTarget(ctx context.Context, projectID uuid.UUID) (db.GetBackupTargetRow, error)
}

// Target is one project's backup target, ready to use for the length of one job:
// the saved row, the parsed age recipient and an S3 client with the credentials
// opened. Close it when the job ends.
type Target struct {
	// Row is the saved target. Its SealedCredentials are the sealed bytes, never opened ones.
	Row       db.GetBackupTargetRow
	Recipient *age.X25519Recipient
	Store     *Store
}

// Close drops the S3 client, and with it the only reference to the opened
// credentials. (Go strings cannot be wiped; the JSON bytes the credentials were
// parsed from are zeroed as soon as they are parsed.)
func (t *Target) Close() {
	if t != nil {
		t.Store = nil
	}
}

// LoadedRow is what is known about a target even when it cannot be used: the
// saved row, so a caller can still record a result against its revision.
type LoadedRow struct {
	Row   db.GetBackupTargetRow
	Found bool
}

// LoadTarget loads the project's target and builds its client. It fails with a
// fixed code: not_configured (no row), credentials_unreadable (the sealed
// credentials do not open, for example the agent's key changed), recipient_invalid
// (the saved age key does not parse). On a failure after the row was found, the
// row is still returned, so the caller can record the result for its revision.
func LoadTarget(ctx context.Context, st TargetStore, open Opener, net Net, projectID uuid.UUID) (*Target, LoadedRow, error) {
	row, err := st.GetBackupTarget(ctx, projectID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, LoadedRow{}, fail(contracts.BackupErrNotConfigured)
	}
	if err != nil {
		return nil, LoadedRow{}, errors.New("load backup target failed")
	}
	loaded := LoadedRow{Row: row, Found: true}
	rec, err := ParseRecipient(row.AgeRecipient)
	if err != nil {
		return nil, loaded, err
	}
	store, err := openStore(open, net, row.Endpoint, row.Region, row.Bucket, row.SealedCredentials, row.KeyID)
	if err != nil {
		return nil, loaded, err
	}
	return &Target{Row: row, Recipient: rec, Store: store}, loaded, nil
}

// openStore opens the sealed credentials and builds the S3 client. The project
// target and the system backup settings share it. Errors are fixed codes.
func openStore(open Opener, net Net, endpoint, region, bucket string, sealed []byte, keyID string) (*Store, error) {
	sec, err := open(sealed, keyID)
	if err != nil {
		return nil, fail(contracts.BackupErrCredentialsUnreadable)
	}
	buf := []byte(sec.Value())
	creds, err := parseCredentials(buf) // zeroes buf
	if err != nil {
		return nil, err
	}
	return NewStore(S3Config{
		Endpoint: endpoint, Region: region, Bucket: bucket,
		AccessKeyID: creds.AccessKeyID, SecretAccessKey: creds.SecretAccessKey,
		RootCAs: net.RootCAs, AllowPrivate: net.AllowPrivate,
	})
}

// parseCredentials reads the credentials JSON and zeroes buf. The error never
// echoes the input.
func parseCredentials(buf []byte) (contracts.BackupCredentials, error) {
	var c contracts.BackupCredentials
	err := json.Unmarshal(buf, &c)
	for i := range buf {
		buf[i] = 0
	}
	if err != nil || c.AccessKeyID == "" || c.SecretAccessKey == "" {
		return contracts.BackupCredentials{}, fail(contracts.BackupErrCredentialsUnreadable)
	}
	return c, nil
}
