// age keys for project backups, made in the browser.
//
// The private key is made here, shown once, and never leaves the page: it is not
// sent to the server, not put in the query cache, local or session storage, a
// cookie or a URL. This module keeps nothing: it only returns values, and the
// caller holds the private key in a ref and drops it.
//
// age-encryption is pure TypeScript on WebCrypto (no eval, no WebAssembly), so it
// runs under the page's CSP unchanged. It costs about 54 kB gzip, so it
// is loaded with import() when it is first needed and stays out of the main bundle.

export type AgeKeyPair = { privateKey: string; recipient: string };

export async function generateAgeKey(): Promise<AgeKeyPair> {
  const age = await import("age-encryption");
  const privateKey = await age.generateX25519Identity();
  return { privateKey, recipient: await age.identityToRecipient(privateKey) };
}

// An X25519 recipient: "age1" plus 58 bech32 characters, with a valid checksum.
// Matches the panel server's check and the database CHECK.
const SHAPE = /^age1[02-9ac-hj-np-z]{58}$/;

export async function isAgeRecipient(s: string): Promise<boolean> {
  if (!SHAPE.test(s)) return false;
  try {
    const age = await import("age-encryption");
    new age.Encrypter().addRecipient(s);
    return true;
  } catch {
    return false;
  }
}

// A pasted private key: length, no spaces and the bech32 checksum, nothing else.
// Returns false for anything that does not parse; the value is never kept or echoed.
export async function isAgeIdentity(s: string): Promise<boolean> {
  // No shape test with the key prefix spelled out: that string marks the age chunk
  // in the bundle test, and this file is in the main bundle.
  const v = s.trim();
  if (v.length < 60 || v.length > 200 || /\s/.test(v)) return false;
  try {
    const age = await import("age-encryption");
    await age.identityToRecipient(s.trim());
    return true;
  } catch {
    return false;
  }
}

// The file a person downloads: the same layout as `age-keygen`, so every age tool
// reads it. Contains the private key.
export function keyFileText(k: AgeKeyPair, when = new Date()): string {
  return `# created: ${when.toISOString()}\n# public key: ${k.recipient}\n${k.privateKey}\n`;
}

// A download through a Blob URL: an <a download> is not restricted by the CSP. The
// URL is revoked straight away.
export function downloadText(filename: string, text: string): void {
  const url = URL.createObjectURL(new Blob([text], { type: "text/plain" }));
  const a = document.createElement("a");
  a.href = url;
  a.download = filename;
  a.rel = "noopener";
  document.body.append(a);
  a.click();
  a.remove();
  setTimeout(() => URL.revokeObjectURL(url), 1000);
}

export const KEY_CONFIRM_CHARS = 6;
export const lastChars = (key: string, n = KEY_CONFIRM_CHARS) => key.slice(-n);
