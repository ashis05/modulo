import { readFileSync } from "node:fs";
import { join } from "node:path";
import { mountSpa } from "@server/spa";
import { Hono } from "hono";
import { describe, expect, it } from "vitest";

const publicDir = join(__dirname, "../public");

describe("favicon", () => {
  const app = new Hono();
  mountSpa(app, publicDir, "<!doctype html><title>spa</title>");

  it("/favicon.ico is the icon file, not the SPA fallback", async () => {
    const res = await app.request("/favicon.ico");
    expect(res.status).toBe(200);
    expect(res.headers.get("content-type")).toMatch(/^image\/(x-icon|vnd\.microsoft\.icon)/);
    const bytes = new Uint8Array(await res.arrayBuffer());
    // ICO header: reserved 0, type 1, then the image count (16, 32 and 48 px).
    expect([...bytes.slice(0, 6)]).toEqual([0, 0, 1, 0, 3, 0]);
  });

  it("a query string (cache busting) still serves the icon", async () => {
    const res = await app.request("/favicon.ico?v=3");
    expect(res.headers.get("content-type")).toMatch(/^image\//);
  });

  it("index.html links the icons with the cache-busting version", () => {
    const html = readFileSync(join(__dirname, "../src/web/index.html"), "utf8");
    const icons = html.match(/<link rel="(?:icon|apple-touch-icon)"[^>]*>/g) ?? [];
    expect(icons.length).toBe(5);
    for (const l of icons) expect(l).toContain("?v=3");
    expect(html).toContain('href="/favicon.ico?v=3"');
  });
});
