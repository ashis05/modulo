import { createElement } from "react";
import { renderToStaticMarkup } from "react-dom/server";
import { describe, expect, it } from "vitest";
import { BackupsR2Help, R2_FIELD_MAP } from "../src/web/components/BackupsR2Help";
import { LiveLogs } from "../src/web/components/obs/LiveLogs";

describe("R2 backups help", () => {
  const html = renderToStaticMarkup(createElement(BackupsR2Help));
  it("renders collapsed with the steps and the endpoints", () => {
    expect(html).toContain("<details");
    expect(html).not.toContain("<details open");
    expect(html).toContain("How to connect Cloudflare R2");
    expect(html).toContain("Object Read &amp; Write");
    expect(html).toContain("r2.cloudflarestorage.com");
    expect(html).toContain("eu.r2.cloudflarestorage.com");
    expect(html).toContain("write-only");
    expect(html).toContain("lost for good");
  });
  it("maps every value to a real form field label", async () => {
    const fs = await import("node:fs");
    for (const file of ["ProjectBackups", "PlatformBackups"]) {
      const src = fs.readFileSync(`src/web/routes/${file}.tsx`, "utf8");
      expect(src).toContain("<BackupsR2Help />");
      for (const r of R2_FIELD_MAP) expect(src).toContain(`label="${r.field}"`);
    }
    for (const r of R2_FIELD_MAP) expect(html).toContain(r.field.replace("&", "&amp;"));
  });
});

describe("runtime logs default view", () => {
  it("is all streams, no level filter, following the tail", async () => {
    const fs = await import("node:fs");
    const src = fs.readFileSync("src/web/components/obs/LiveLogs.tsx", "utf8");
    expect(src).toContain('useState<StreamFilter>("all")');
    expect(src).toContain("useState(true)"); // follow
    expect(src).toContain("stdout + stderr");
    expect(src.toLowerCase()).not.toContain("level");
    expect(typeof LiveLogs).toBe("function");
  });
});
