import { createHash, createHmac } from "node:crypto";
import sodium from "libsodium-wrappers";
import { describe, expect, it } from "vitest";
import {
  fromBase64,
  generatePassword,
  redisHash,
  scramVerifier,
  sealedCredential,
  toBase64,
} from "../src/web/lib/dbcredential";

describe("generatePassword", () => {
  it("is 43 base64url characters and different every time", () => {
    const a = generatePassword();
    const b = generatePassword();
    expect(a).toMatch(/^[A-Za-z0-9_-]{43}$/);
    expect(a).not.toBe(b);
  });
});

describe("scramVerifier", () => {
  // RFC 7677 section 3: user "user", password "pencil", 4096 iterations.
  const salt = fromBase64("W22ZaJ0SNY7soEsUEjb6gQ==");

  it("has the shape Postgres stores", async () => {
    const v = await scramVerifier("pencil", salt);
    expect(v).toMatch(
      /^SCRAM-SHA-256\$4096:W22ZaJ0SNY7soEsUEjb6gQ==\$[A-Za-z0-9+/]{43}=:[A-Za-z0-9+/]{43}=$/,
    );
  });

  it("checks out against the RFC 7677 exchange (client proof and server signature)", async () => {
    const v = await scramVerifier("pencil", salt);
    const [, rest] = v.split("$4096:");
    const [, keys] = rest?.split("$") ?? [];
    const [stored, server] = (keys ?? "").split(":").map(fromBase64);
    const authMessage =
      "n=user,r=rOprNGfwEbeRWgbNEkqO," +
      "r=rOprNGfwEbeRWgbNEkqO%hvYDpWUa2RaTCAfuxFIlj)hNlF$k0,s=W22ZaJ0SNY7soEsUEjb6gQ==,i=4096," +
      "c=biws,r=rOprNGfwEbeRWgbNEkqO%hvYDpWUa2RaTCAfuxFIlj)hNlF$k0";
    // The server side: ClientKey = proof XOR HMAC(StoredKey, auth); SHA256(ClientKey) == StoredKey.
    const proof = fromBase64("dHzbZapWIk4jUhN+Ute9ytag9zjfMHgsqmmiz7AndVQ=");
    const sig = createHmac("sha256", Buffer.from(stored as Uint8Array))
      .update(authMessage)
      .digest();
    const clientKey = Buffer.from(proof.map((b, i) => b ^ (sig[i] as number)));
    expect(createHash("sha256").update(clientKey).digest("base64")).toBe(
      toBase64(stored as Uint8Array),
    );
    const serverSig = createHmac("sha256", Buffer.from(server as Uint8Array))
      .update(authMessage)
      .digest("base64");
    expect(serverSig).toBe("6rriTRBi23WpRR/wtup+mMhUZUn/dB5nLTJRsjl95G4=");
  });

  it("uses a fresh random salt each time", async () => {
    expect(await scramVerifier("x")).not.toBe(await scramVerifier("x"));
  });
});

describe("redisHash", () => {
  it("is lowercase hex SHA-256 (known vector)", async () => {
    expect(await redisHash("abc")).toBe(
      "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad",
    );
  });
});

describe("sealedCredential", () => {
  it("only the agent's private key opens it, and it holds the verifier, not the password", async () => {
    await sodium.ready;
    const kp = sodium.crypto_box_keypair();
    const pw = generatePassword();
    for (const [kind, prefix] of [
      ["postgres", "SCRAM-SHA-256$4096:"],
      ["redis", ""],
    ] as const) {
      const sealed = await sealedCredential(kind, pw, toBase64(kp.publicKey));
      expect(sealed).not.toContain(pw);
      const opened = sodium.to_string(
        sodium.crypto_box_seal_open(fromBase64(sealed), kp.publicKey, kp.privateKey),
      );
      expect(opened.startsWith(prefix)).toBe(true);
      expect(opened).not.toContain(pw);
      if (kind === "redis") expect(opened).toBe(await redisHash(pw));
    }
  });

  it("refuses a key of the wrong size", async () => {
    await expect(sealedCredential("redis", "x", toBase64(new Uint8Array(5)))).rejects.toThrow(
      "bad_agent_key",
    );
  });
});
