import { fileURLToPath } from "node:url";
import tailwindcss from "@tailwindcss/vite";
import react from "@vitejs/plugin-react";
import { defineConfig } from "vite";

const r = (p: string) => fileURLToPath(new URL(p, import.meta.url));

// The browser always talks to :3000, so the GitHub callback URL
// (http://localhost:3000/api/auth/callback/github) works in development.
// Vite proxies /api to the Hono server on :3001.
export default defineConfig({
  root: "src/web",
  publicDir: r("./public"),
  plugins: [react(), tailwindcss()],
  resolve: {
    alias: {
      "@web": r("./src/web"),
      "@server": r("./src/server"),
      "@shared": r("./src/shared"),
    },
  },
  server: {
    port: 3000,
    strictPort: true,
    proxy: {
      "/api/": { target: "http://127.0.0.1:3001", changeOrigin: false },
    },
  },
  build: {
    outDir: r("./dist/web"),
    emptyOutDir: true,
  },
});
