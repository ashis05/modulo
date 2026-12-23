package secrets

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

var quiet = slog.New(slog.NewTextHandler(io.Discard, nil))

type vector struct {
	PublicKeyHex  string `json:"publicKeyHex"`
	PrivateKeyHex string `json:"privateKeyHex"`
	Plaintext     string `json:"plaintext"`
	SealedBase64  string `json:"sealedBase64"`
}

// The panel's libsodium sealed this fixture (panel/scripts/gen-seal-fixture.ts).
func TestOpensPanelSealedFixture(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "contracts", "testdata", "sealed_box.json"))
	if err != nil {
		t.Fatal(err)
	}
	var v vector
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatal(err)
	}
	priv, _ := hex.DecodeString(v.PrivateKeyHex)
	k, err := FromPrivate(priv)
	if err != nil {
		t.Fatal(err)
	}
	if got := hex.EncodeToString(k.Public()); got != v.PublicKeyHex {
		t.Fatalf("derived public key %s, fixture says %s", got, v.PublicKeyHex)
	}
	sealed, _ := base64.StdEncoding.DecodeString(v.SealedBase64)
	plain, err := k.Open(sealed)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if string(plain) != v.Plaintext {
		t.Fatalf("got %q, want %q", plain, v.Plaintext)
	}
}

func TestSealOpenRoundTripAndWrongKey(t *testing.T) {
	k, err := LoadOrCreate(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	sealed, err := Seal(k.Public(), []byte("hunter2"))
	if err != nil {
		t.Fatal(err)
	}
	plain, err := k.Open(sealed)
	if err != nil || string(plain) != "hunter2" {
		t.Fatalf("round trip: %q, %v", plain, err)
	}
	other, _ := LoadOrCreate(t.TempDir())
	if _, err := other.Open(sealed); err == nil {
		t.Fatal("a different key opened the value")
	}
	if _, err := k.Open([]byte("not a sealed box")); err == nil {
		t.Fatal("garbage opened")
	}
}

func TestLoadOrCreateKeepsKeyAndMode(t *testing.T) {
	dir := t.TempDir()
	a, err := LoadOrCreate(dir)
	if err != nil {
		t.Fatal(err)
	}
	b, err := LoadOrCreate(dir)
	if err != nil {
		t.Fatal(err)
	}
	if a.KeyID != b.KeyID || len(a.KeyID) != 16 {
		t.Fatalf("key changed or odd id: %q %q", a.KeyID, b.KeyID)
	}
	st, err := os.Stat(filepath.Join(dir, "box.key"))
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode().Perm() != 0o400 {
		t.Fatalf("mode %v, want 0400", st.Mode().Perm())
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 1 {
		t.Fatalf("leftover files in keys dir: %v", entries)
	}
}

func TestSecretNeverPrints(t *testing.T) {
	s := NewSecret("topsecret")
	j, _ := json.Marshal(map[string]Secret{"K": s})
	var buf strings.Builder
	slog.New(slog.NewTextHandler(&buf, nil)).Info("x", "k", s)
	for name, out := range map[string]string{
		"String": s.String(), "fmt": fmt.Sprintf("%v %+v %#v %s", s, s, s, s), "json": string(j), "slog": buf.String(),
	} {
		if strings.Contains(out, "topsecret") {
			t.Fatalf("%s leaked the value: %s", name, out)
		}
	}
	if s.Value() != "topsecret" {
		t.Fatal("Value() lost the value")
	}
}

func TestRedactor(t *testing.T) {
	env := map[string]Secret{
		"DB":    NewSecret("p4ssw0rd-long"),
		"SHORT": NewSecret("1"),
		"PRE":   NewSecret("abcd"),
		"PRE2":  NewSecret("abcdef"),
	}
	r := NewRedactor(env)
	got := r.Redact("connect p4ssw0rd-long failed; flag=1; x abcdef abcd")
	if strings.Contains(got, "p4ssw0rd-long") || strings.Contains(got, "abcd") {
		t.Fatalf("not redacted: %s", got)
	}
	if !strings.Contains(got, "flag=1") {
		t.Fatalf("short values must be left alone: %s", got)
	}
	if (*Redactor)(nil).Redact("x") != "x" || NewRedactor(nil).Redact("x") != "x" {
		t.Fatal("empty redactor changed text")
	}
}

// fakeStore is an in-memory Store.
type fakeStore struct {
	key  *db.PlatformKey
	rows []db.ListSealedForAppRow
}

func (f *fakeStore) GetPlatformKey(_ context.Context, _ string) (db.PlatformKey, error) {
	if f.key == nil {
		return db.PlatformKey{}, pgx.ErrNoRows
	}
	return *f.key, nil
}

func (f *fakeStore) UpsertPlatformKey(_ context.Context, a db.UpsertPlatformKeyParams) error {
	f.key = &db.PlatformKey{Name: a.Name, KeyID: a.KeyID, PublicKey: a.PublicKey}
	return nil
}

func (f *fakeStore) ListSealedForApp(_ context.Context, _ db.ListSealedForAppParams) ([]db.ListSealedForAppRow, error) {
	return f.rows, nil
}

type counter bool

func (c counter) HasEnvVars(context.Context) (bool, error) { return bool(c), nil }

func TestInitPublishesAndRefusesSilentOverwrite(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	st := &fakeStore{}
	svc, err := Init(ctx, dir, st, counter(false), quiet)
	if err != nil {
		t.Fatal(err)
	}
	if st.key == nil || st.key.KeyID != svc.KeyID() || st.key.Name != KeyName {
		t.Fatalf("key not published: %+v", st.key)
	}
	published := st.key.KeyID

	// Volume replaced, no env rows: the published key follows the disk.
	dir2 := t.TempDir()
	svc2, err := Init(ctx, dir2, st, counter(false), quiet)
	if err != nil {
		t.Fatal(err)
	}
	if st.key.KeyID != svc2.KeyID() || st.key.KeyID == published {
		t.Fatal("published key did not follow the new disk key")
	}

	// Volume replaced again, but env rows exist: keep the old published key.
	keep := st.key.KeyID
	if _, err := Init(ctx, t.TempDir(), st, counter(true), quiet); err != nil {
		t.Fatal(err)
	}
	if st.key.KeyID != keep {
		t.Fatal("published key was overwritten while env vars exist")
	}

	// Explicit rotation.
	t.Setenv("MODULO_ROTATE_KEY", "1")
	svc4, err := Init(ctx, t.TempDir(), st, counter(true), quiet)
	if err != nil {
		t.Fatal(err)
	}
	if st.key.KeyID != svc4.KeyID() {
		t.Fatal("MODULO_ROTATE_KEY=1 did not rotate")
	}
}

func sealFor(t *testing.T, k *Keypair, v string) []byte {
	t.Helper()
	s, err := Seal(k.Public(), []byte(v))
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// The query already merges project and app rows (the app wins, via DISTINCT
// ON); LoadEnv must open each row it returns and keep project-only keys.
func TestLoadEnv(t *testing.T) {
	k, _ := LoadOrCreate(t.TempDir())
	st := &fakeStore{rows: []db.ListSealedForAppRow{
		{Key: "A", SealedValue: sealFor(t, k, "2")}, // app value (project A=1 lost in SQL)
		{Key: "ONLY_PROJECT", SealedValue: sealFor(t, k, "p")},
	}}
	svc := NewService(k, st, quiet)
	env, err := svc.LoadEnv(context.Background(), uuid.New(), uuid.New())
	if err != nil {
		t.Fatal(err)
	}
	if env["A"].Value() != "2" || env["ONLY_PROJECT"].Value() != "p" || len(env) != 2 {
		t.Fatalf("unexpected env: %v", env)
	}

	// A value sealed with another key fails by name, without the value.
	stranger, _ := LoadOrCreate(t.TempDir())
	st.rows = append(st.rows, db.ListSealedForAppRow{Key: "BAD", SealedValue: sealFor(t, stranger, "leakme")})
	_, err = svc.LoadEnv(context.Background(), uuid.New(), uuid.New())
	if err == nil || !strings.Contains(err.Error(), "BAD") || strings.Contains(err.Error(), "leakme") {
		t.Fatalf("want an error naming BAD only, got %v", err)
	}
}

func TestSealRejectsShortKey(t *testing.T) {
	if _, err := Seal(make([]byte, 5), nil); err == nil {
		t.Fatal("short key accepted")
	}
}

func TestSealOwnRoundTrip(t *testing.T) {
	k, err := LoadOrCreate(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	svc := NewService(k, nil, nil)
	sealed, keyID, err := svc.SealOwn([]byte("db-password"))
	if err != nil {
		t.Fatal(err)
	}
	if keyID != svc.KeyID() || keyID == "" {
		t.Fatalf("key id %q", keyID)
	}
	got, err := svc.OpenSealed(sealed, keyID)
	if err != nil || got.Value() != "db-password" {
		t.Fatalf("open: %v", err)
	}
	if _, err := svc.OpenSealed(sealed, "other-key"); err == nil {
		t.Fatal("a different key id must fail")
	}
}
