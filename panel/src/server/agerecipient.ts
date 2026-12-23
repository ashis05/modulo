import { createHash } from "node:crypto";
import { Encrypter } from "age-encryption";

// An age X25519 recipient is "age1" plus 58 bech32 characters. The shape check
// rejects the library's other recipient kinds (post-quantum, tag, plugin), which
// the agent's age code does not take; the library call below checks the bech32
// checksum, so a typo is caught here and not at the first backup.
const SHAPE = /^age1[02-9ac-hj-np-z]{58}$/;

export function isAgeRecipient(s: string): boolean {
  if (!SHAPE.test(s)) return false;
  try {
    new Encrypter().addRecipient(s);
    return true;
  } catch {
    return false;
  }
}

// First 12 hex digits of sha256(recipient). Shown in the panel and stamped on
// every backup, so a changed key stands out. The agent computes the same value
// (backup.Fingerprint in Go).
export function recipientFingerprint(recipient: string): string {
  return createHash("sha256").update(recipient).digest("hex").slice(0, 12);
}
