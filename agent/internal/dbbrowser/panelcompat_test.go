package dbbrowser

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ashis05/modulo/agent/internal/secrets"
	"github.com/ashis05/modulo/contracts"
	"golang.org/x/crypto/nacl/box"
)

// The panel opens results with libsodium (panel/src/server/routes/dbresult.ts:
// crypto_box_seal_open with a key pair from crypto_box_keypair, and the public
// key as ORIGINAL base64 in DbRequestInput.result_key). This seals a body the way
// finish() does and opens it with the same libsodium calls, so a format mismatch
// cannot slip through. Skipped when node or the panel's libsodium is not installed.
func TestResultOpensWithThePanelsLibsodium(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("no node")
	}
	var modules string
	wd, _ := os.Getwd()
	for dir := wd; dir != filepath.Dir(dir); dir = filepath.Dir(dir) {
		c := filepath.Join(dir, "panel", "node_modules")
		if _, err := os.Stat(filepath.Join(c, "libsodium-wrappers")); err == nil {
			modules = c
			break
		}
	}
	if modules == "" {
		t.Skip("panel/node_modules/libsodium-wrappers not installed")
	}
	pub, prv, _ := box.GenerateKey(rand.Reader)
	// the panel's resultKey is sodium.to_base64(publicKey, ORIGINAL): standard base64
	resultKey := base64.StdEncoding.EncodeToString(pub[:])
	key, err := base64.StdEncoding.DecodeString(resultKey)
	if err != nil || len(key) != 32 {
		t.Fatal("result_key does not decode")
	}
	v := "héllo ☃ 'quote' \"dq\""
	body := contracts.DbResultBody{MS: 12, Columns: []contracts.DbColumn{{Name: "a", Type: "text"}}, Rows: [][]contracts.DbCell{{{V: &v}}}}
	plain, _ := json.Marshal(body)
	sealed, err := secrets.Seal(key, plain)
	if err != nil {
		t.Fatal(err)
	}
	script := `
const sodium = require("libsodium-wrappers");
(async () => {
  await sodium.ready;
  const [sealed, pub, prv] = process.argv.slice(2).map((s) => sodium.from_base64(s, sodium.base64_variants.ORIGINAL));
  const plain = sodium.crypto_box_seal_open(sealed, pub, prv);
  process.stdout.write(sodium.to_string(plain));
})().catch((e) => { console.error("FAIL " + e.message); process.exit(1); });
`
	file := filepath.Join(t.TempDir(), "open.cjs")
	if err := os.WriteFile(file, []byte(script), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(node, file,
		base64.StdEncoding.EncodeToString(sealed), resultKey, base64.StdEncoding.EncodeToString(prv[:]))
	cmd.Env = append(os.Environ(), "NODE_PATH="+modules)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("libsodium could not open the result: %v %s", err, out)
	}
	var got contracts.DbResultBody
	if err := json.Unmarshal(out, &got); err != nil || got.MS != 12 || got.Rows[0][0].V == nil || !strings.Contains(*got.Rows[0][0].V, "☃") {
		t.Fatalf("round trip: %v %s", err, out)
	}
}
