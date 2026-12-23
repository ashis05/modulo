// Creates or drops the throwaway database that `make gen` builds from the
// migrations. drizzle-kit pull's output order depends on the database's
// history, so generating from a fresh database keeps it reproducible.
//
//   tsx scripts/gen-db.ts create|drop <database-url>
//   tsx scripts/gen-db.ts fks <database-url> <out.json>
//
// `fks` writes the true column order and the tables of every composite foreign key (drizzle-kit
// pull returns the referenced columns in a random order).

import { writeFileSync } from "node:fs";
import postgres from "postgres";

const [action, url, out] = process.argv.slice(2);
if (action === "fks" && url && out) {
  const db = postgres(url, { onnotice: () => {} });
  try {
    const rows = await db`
      SELECT c.conname AS name,
        c.conrelid::regclass::text AS tbl,
        c.confrelid::regclass::text AS ftbl,
        ARRAY(SELECT a.attname FROM unnest(c.conkey) WITH ORDINALITY k(n, o)
              JOIN pg_attribute a ON a.attrelid = c.conrelid AND a.attnum = k.n ORDER BY k.o) AS cols,
        ARRAY(SELECT a.attname FROM unnest(c.confkey) WITH ORDINALITY k(n, o)
              JOIN pg_attribute a ON a.attrelid = c.confrelid AND a.attnum = k.n ORDER BY k.o) AS fcols
      FROM pg_constraint c
      WHERE c.contype = 'f' AND cardinality(c.conkey) > 1
      ORDER BY c.conname`;
    writeFileSync(out, `${JSON.stringify(rows, null, 2)}\n`);
  } finally {
    await db.end();
  }
  process.exit(0);
}
if ((action !== "create" && action !== "drop") || !url) {
  console.error("usage: gen-db.ts create|drop <database-url>");
  process.exit(2);
}

const target = new URL(url);
const name = target.pathname.replace(/^\//, "");
if (!/^[a-z0-9_]+_gen$/.test(name)) {
  // Guard: this script only ever drops a database whose name ends in _gen.
  console.error(`refusing to touch "${name}": the name must end in _gen`);
  process.exit(2);
}

const admin = new URL(url);
admin.pathname = "/postgres";
const sql = postgres(admin.toString(), { onnotice: () => {} });
try {
  await sql`DROP DATABASE IF EXISTS ${sql(name)} WITH (FORCE)`;
  if (action === "create") await sql`CREATE DATABASE ${sql(name)}`;
} finally {
  await sql.end();
}
