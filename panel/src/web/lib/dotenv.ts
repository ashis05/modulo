// Parses pasted `.env` text in the browser, so the user can confirm the keys
// before anything is sent. Values stay in memory; the UI only ever lists keys.

export const KEY_RE = /^[A-Za-z_][A-Za-z0-9_]*$/;
const RESERVED = new Set(["PORT", "HOSTNAME"]);

export type ParsedEnv = {
  vars: Array<{ key: string; value: string }>;
  // Lines that were skipped, by line number and a plain reason. Never the value.
  skipped: Array<{ line: number; reason: string }>;
};

export function keyProblem(key: string): string | null {
  if (key.length > 128) return "Names can be up to 128 characters";
  if (!KEY_RE.test(key)) return "Use letters, digits and underscores, and don't start with a digit";
  if (RESERVED.has(key) || key.startsWith("MODULO_")) return "That name is reserved by modulo";
  return null;
}

export function parseDotenv(text: string): ParsedEnv {
  const byKey = new Map<string, string>();
  const skipped: ParsedEnv["skipped"] = [];
  const lines = text.replace(/\r\n?/g, "\n").split("\n");
  for (const [i, raw] of lines.entries()) {
    const line = raw.trim();
    if (line === "" || line.startsWith("#")) continue;
    const m = /^(?:export\s+)?([^=\s]+)\s*=\s*(.*)$/.exec(line);
    if (!m) {
      skipped.push({ line: i + 1, reason: "Not in KEY=VALUE form" });
      continue;
    }
    const key = m[1] as string;
    let value = m[2] as string;
    const problem = keyProblem(key);
    if (problem) {
      skipped.push({ line: i + 1, reason: problem });
      continue;
    }
    const q = value[0];
    if ((q === '"' || q === "'") && value.length >= 2 && value.endsWith(q)) {
      value = value.slice(1, -1);
      if (q === '"')
        value = value.replace(/\\n/g, "\n").replace(/\\"/g, '"').replace(/\\\\/g, "\\");
    } else {
      // An unquoted value ends at a ` #` comment.
      const hash = value.search(/\s#/);
      if (hash >= 0) value = value.slice(0, hash).trimEnd();
    }
    byKey.set(key, value); // a later line wins, like a shell
  }
  return { vars: [...byKey].map(([key, value]) => ({ key, value })), skipped };
}
