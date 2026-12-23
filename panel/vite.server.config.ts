import { fileURLToPath } from "node:url";
import { defineConfig } from "vite";

const r = (p: string) => fileURLToPath(new URL(p, import.meta.url));

// Bundles the Hono server into dist/server/main.js for production.
// Dependencies stay external and are installed in the image.
export default defineConfig({
  publicDir: false,
  resolve: {
    alias: {
      "@server": r("./src/server"),
      "@shared": r("./src/shared"),
    },
  },
  build: {
    ssr: r("./src/server/main.ts"),
    outDir: r("./dist/server"),
    emptyOutDir: true,
    target: "node26",
  },
});
