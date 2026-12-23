// Runs before every integration test file. Points the server at the
// throwaway database and sets the config it needs. Nothing here reads .env
// files, and nothing outside tests/ imports this.

export {};

const url = process.env.TEST_DATABASE_URL;
if (!url) throw new Error("TEST_DATABASE_URL is not set; run these tests with `make test-int`");

// Same guard as scripts/test-db.ts: only ever a throwaway database.
const name = new URL(url).pathname.replace(/^\//, "");
if (!/^[a-z0-9_]+_test$/.test(name)) {
  throw new Error(`refusing to run against "${name}": the name must end in _test`);
}
if (process.env.NODE_ENV !== "test") throw new Error("integration tests need NODE_ENV=test");

process.env.DATABASE_URL = url;
delete process.env.DATABASE_PASSWORD_FILE;
process.env.BETTER_AUTH_SECRET = "test-secret-test-secret-test-secret-0123456789";
process.env.BETTER_AUTH_URL = "http://localhost:3001";
process.env.GITHUB_CLIENT_ID = "test-client-id";
process.env.GITHUB_CLIENT_SECRET = "test-client-secret";
process.env.GITHUB_WEBHOOK_SECRET = "test-webhook-secret";
// Instance settings (the panel refuses to start in production without APP_DOMAIN).
process.env.APP_DOMAIN = "platform.test";
process.env.INSTANCE_NAME = "modulo";
process.env.GITHUB_APP_SLUG = "test-app";
// No bootstrap admins: tests create their own platform admins.
process.env.MODULO_ADMINS = "";
for (const k of [
  "BETTER_AUTH_SECRET",
  "GITHUB_CLIENT_ID",
  "GITHUB_CLIENT_SECRET",
  "GITHUB_WEBHOOK_SECRET",
]) {
  delete process.env[`${k}_FILE`];
}

// The agent records APP_DOMAIN in platform_settings at startup; the database
// refuses every custom domain until that row exists (migration 00021).
const { db, platformSettings } = await import("@server/db");
await db()
  .insert(platformSettings)
  .values({ baseDomain: process.env.APP_DOMAIN ?? "platform.test" })
  .onConflictDoNothing();
