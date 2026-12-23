import { serveStatic } from "@hono/node-server/serve-static";
import type { Hono } from "hono";

// Serves the built SPA. Unknown non-API paths get index.html so client-side
// routes work on reload. Split from main.ts so tests can mount it.
export function mountSpa(app: Hono, webRoot: string, indexHtml: string) {
  app.use("/*", serveStatic({ root: webRoot }));
  app.get("*", (c) => {
    if (c.req.path.startsWith("/api/")) return c.notFound();
    return c.html(indexHtml);
  });
}
