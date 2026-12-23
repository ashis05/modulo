// Regenerates contracts/testdata/sealed_box.json, the cross-language test
// vector: the panel's libsodium seals a fixed plaintext for a fixed TEST key,
// and the agent's Go test opens it. The key is public in the repo and is used
// nowhere else.
//
//   pnpm --dir panel exec tsx scripts/gen-seal-fixture.ts > ../contracts/testdata/sealed_box.json
import sodium from "libsodium-wrappers";

await sodium.ready;
const seed = new Uint8Array(32).map((_, i) => i + 1);
const kp = sodium.crypto_box_seed_keypair(seed);
const plaintext = "s3cr3t-Value with spaces, = and unicode: héllo ✓";
const sealed = sodium.crypto_box_seal(plaintext, kp.publicKey);
console.log(
  JSON.stringify(
    {
      note: "Sealed by the panel's libsodium (crypto_box_seal) for a TEST key that is used nowhere else.",
      publicKeyHex: sodium.to_hex(kp.publicKey),
      privateKeyHex: sodium.to_hex(kp.privateKey),
      plaintext,
      sealedBase64: sodium.to_base64(sealed, sodium.base64_variants.ORIGINAL),
    },
    null,
    2,
  ),
);
