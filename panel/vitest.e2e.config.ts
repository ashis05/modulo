import { fileURLToPath } from "node:url";
import { defineConfig } from "vitest/config";

const r = (p: string) => fileURLToPath(new URL(p, import.meta.url));

// End-to-end tests: the panel's API code and the REAL agent binary, talking only
// through a throwaway Postgres database, with fake Loki and Prometheus servers
// and real Docker containers. Run them with `make test-e2e` (also part of
// `make test-int`), which builds the agent and the database.
export default defineConfig({
  resolve: {
    alias: {
      "@server": r("./src/server"),
      "@shared": r("./src/shared"),
    },
  },
  test: {
    include: ["tests/e2e/**/*.test.ts"],
    environment: "node",
    setupFiles: ["tests/e2e/setup.ts"],
    testTimeout: 60_000,
    hookTimeout: 60_000,
    // One agent, one database, and the tests share them.
    fileParallelism: false,
  },
});
