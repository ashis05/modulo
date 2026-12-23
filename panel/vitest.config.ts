import { fileURLToPath } from "node:url";
import { defineConfig } from "vitest/config";

const r = (p: string) => fileURLToPath(new URL(p, import.meta.url));

// Unit tests: no database. Integration (tests/int) and end-to-end (tests/e2e) tests have their own
// config and run through `make test-int`.
export default defineConfig({
  resolve: {
    alias: {
      "@web": r("./src/web"),
      "@server": r("./src/server"),
      "@shared": r("./src/shared"),
    },
  },
  test: {
    include: ["tests/**/*.test.ts"],
    exclude: ["tests/int/**", "tests/e2e/**", "node_modules/**"],
    environment: "node",
  },
});
