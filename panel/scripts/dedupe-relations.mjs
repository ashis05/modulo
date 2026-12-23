// Drizzle-kit pull emits a duplicate key in relations.ts for a table with two
// composite foreign keys that share a column (domains: app_id, project_id).
// A duplicate key is a TypeScript error. The panel doesn't use the relational
// query API, so keeping the first of each key is enough. Called by post-gen.sh.
import { readFileSync, writeFileSync } from "node:fs";

const file = new URL("../src/server/db/generated/relations.ts", import.meta.url);
const out = [];
let seen = new Set();
let skipping = false;
for (const line of readFileSync(file, "utf8").split("\n")) {
  if (line.startsWith("export const ")) seen = new Set();
  const m = /^\t(\w+): (?:one|many)\(/.exec(line);
  if (m) {
    skipping = seen.has(m[1]);
    seen.add(m[1]);
  } else if (/^\}\)\);?$/.test(line)) {
    skipping = false;
  }
  if (!skipping) out.push(line);
}
writeFileSync(file, out.join("\n"));
