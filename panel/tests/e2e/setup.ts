// Runs before every end-to-end test file. Like tests/int/setup.ts, but for the
// database `make test-e2e` builds (its name must end in _e2e_test): the real
// agent binary connects to the same database, so it must never be a shared one.

export {};

const url = process.env.TEST_E2E_DATABASE_URL;
if (!url) throw new Error("TEST_E2E_DATABASE_URL is not set; run these tests with `make test-e2e`");

const name = new URL(url).pathname.replace(/^\//, "");
if (!/^[a-z0-9_]+_e2e_test$/.test(name)) {
  throw new Error(`refusing to run against "${name}": the name must end in _e2e_test`);
}
if (process.env.NODE_ENV !== "test") throw new Error("end-to-end tests need NODE_ENV=test");
if (!process.env.E2E_AGENT_BIN)
  throw new Error("E2E_AGENT_BIN (the built modulo-agent) is not set");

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
process.env.MODULO_ADMINS = "";
for (const k of [
  "BETTER_AUTH_SECRET",
  "GITHUB_CLIENT_ID",
  "GITHUB_CLIENT_SECRET",
  "GITHUB_WEBHOOK_SECRET",
]) {
  delete process.env[`${k}_FILE`];
}
