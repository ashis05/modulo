import { readFileSync } from "node:fs";
import sodium from "libsodium-wrappers";
import { describe, expect, it } from "vitest";

// The same fixture the agent's Go test opens (agent/internal/secrets).
const fixture = JSON.parse(
  readFileSync(new URL("../../contracts/testdata/sealed_box.json", import.meta.url), "utf8"),
) as { publicKeyHex: string; privateKeyHex: string; plaintext: string; sealedBase64: string };

describe("sealed box fixture", () => {
  it("opens with libsodium and matches the key pair", async () => {
    await sodium.ready;
    const pub = sodium.from_hex(fixture.publicKeyHex);
    const priv = sodium.from_hex(fixture.privateKeyHex);
    const sealed = sodium.from_base64(fixture.sealedBase64, sodium.base64_variants.ORIGINAL);
    expect(sodium.to_string(sodium.crypto_box_seal_open(sealed, pub, priv))).toBe(
      fixture.plaintext,
    );
    expect(sodium.to_hex(sodium.crypto_scalarmult_base(priv))).toBe(fixture.publicKeyHex);
  });
});
