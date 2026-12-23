import { fileURLToPath } from "node:url";
import { defineConfig } from "vitest/config";

const r = (p: string) => fileURLToPath(new URL(p, import.meta.url));

// Integration tests: the real Hono app against a real Postgres. Run them
// with `make test-int`, which builds and drops the modulo_test database.
export default defineConfig({
  resolve: {
    alias: {
      "@server": r("./src/server"),
      "@shared": r("./src/shared"),
    },
  },
  test: {
    include: ["tests/int/**/*.test.ts"],
    environment: "node",
    setupFiles: ["tests/int/setup.ts"],
    testTimeout: 20_000,
    // One database for all files, and some count platform-wide limits.
    fileParallelism: false,
  },
});
