import { join } from "node:path";
import { fileURLToPath } from "node:url";
import { describe, expect, it } from "vitest";
import { ownerOffenders } from "./owner-scan";

// Source half of the installation-word check. The built bundle half lives in
// headers.test.ts ("the built SPA"), which already makes the temp build: two
// parallel `vite build` runs in one project refuse to start.
describe("installation-specific strings", () => {
  it("are absent from the web app source and index.html", () => {
    const web = join(fileURLToPath(new URL("..", import.meta.url)), "src/web");
    expect(ownerOffenders(web)).toEqual([]);
  });
});
