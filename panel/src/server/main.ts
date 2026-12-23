import { readFile } from "node:fs/promises";
import { serve } from "@hono/node-server";
import { Hono } from "hono";
import { api } from "./app";
import { config } from "./config";
import { securityHeaders } from "./headers";
import { expireDumpsAfterRestart } from "./routes/dumps";
import { mountSpa } from "./spa";

const port = Number(process.env.PORT ?? 3000);
const hostname = process.env.HOST ?? "0.0.0.0";
const isProd = process.env.NODE_ENV === "production";

// Read all config now, so a missing secret stops the panel at startup with a
// message naming the variable, not on the first request.
config();

// Dump keys live in memory only, so any dump still open belongs to a previous process
// and can never be read: end them now (the agent deletes their chunks).
await expireDumpsAfterRestart().catch(() => console.error("dump: restart cleanup failed"));

const app = new Hono();
// Also set inside the API (app.ts); this covers the SPA files and 404s too.
app.use(securityHeaders);
app.route("/", api);

if (isProd) {
  const webRoot = new URL("../web/", import.meta.url).pathname;
  const indexHtml = await readFile(`${webRoot}index.html`, "utf8");
  mountSpa(app, webRoot, indexHtml);
}

const server = serve({ fetch: app.fetch, port, hostname }, (info) => {
  console.log(`modulo panel listening on :${info.port}`);
});

for (const signal of ["SIGINT", "SIGTERM"] as const) {
  process.on(signal, () => {
    server.close(() => process.exit(0));
  });
}
