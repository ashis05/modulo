// Creates or drops the throwaway database for `make test-int`.
//
//   tsx scripts/test-db.ts create|drop <database-url>
//
// The caller runs goose against it between the two. Refuses any database
// whose name doesn't end in _test, so it can never touch dev data.

import postgres from "postgres";

const [action, url] = process.argv.slice(2);
if ((action !== "create" && action !== "drop") || !url) {
  console.error("usage: test-db.ts create|drop <database-url>");
  process.exit(2);
}

const name = new URL(url).pathname.replace(/^\//, "");
if (!/^[a-z0-9_]+_test$/.test(name)) {
  console.error(`refusing to touch "${name}": the name must end in _test`);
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
