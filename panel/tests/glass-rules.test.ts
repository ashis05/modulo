import { readdirSync, readFileSync } from "node:fs";
import { join, relative } from "node:path";
import { describe, expect, it } from "vitest";

// Design rules: blur only in glass.css; no glass on logs, tables, console,
// grids or metrics; no handwriting fonts anywhere; only the two Geist faces are bundled.

const web = join(__dirname, "../src/web");

function walk(dir: string): string[] {
  return readdirSync(dir, { withFileTypes: true }).flatMap((e) =>
    e.isDirectory() ? walk(join(dir, e.name)) : [join(dir, e.name)],
  );
}
const all = walk(web);
const rel = (f: string) => relative(web, f);
const text = (f: string) => readFileSync(f, "utf8");
const source = all.filter((f) => /\.(css|tsx?|html)$/.test(f));

describe("glass rules", () => {
  it("backdrop-filter appears only in styles/glass.css", () => {
    const hits = source.filter((f) => /backdrop-filter/.test(text(f))).map(rel);
    expect(hits).toEqual(["styles/glass.css"]);
  });

  it("no glass class on logs, tables, console, grids or metrics", () => {
    const guarded = all.filter((f) => {
      const r = rel(f);
      return (
        /^routes\/[^/]*Log[^/]*\.tsx$/.test(r) ||
        /^routes\/(DatabaseTables|DatabaseConsole|DatabaseObs|RedisKeys)\.tsx$/.test(r) ||
        /^components\/(GridSheet|SqlEditor)\.tsx$/.test(r) ||
        /^components\/obs\//.test(r)
      );
    });
    expect(guarded.length).toBeGreaterThan(5);
    const hits = guarded.filter((f) => /(^|[^\w-])glass(-[a-z]+)?\b/.test(text(f))).map(rel);
    expect(hits).toEqual([]);
  });

  it("no font-family names a handwriting font", () => {
    const bad =
      /caveat|cursive|handwrit|comic|segoe script|bradley hand|kalam|patrick hand|shadows into light|permanent marker/i;
    const hits = source
      .filter((f) =>
        text(f)
          .match(/font-family[^;}]*|fontFamily[^,}]*/g)
          ?.some((m) => bad.test(m)),
      )
      .map(rel);
    expect(hits).toEqual([]);
  });
});

describe("bundled fonts", () => {
  it("fonts/ holds only the two Geist files and their licence", () => {
    expect(readdirSync(join(web, "fonts")).sort()).toEqual([
      "OFL.txt",
      "geist-mono.woff2",
      "geist.woff2",
    ]);
  });

  it("tokens.css declares Geist and Geist Mono and nothing else", () => {
    const css = text(join(web, "styles/tokens.css"));
    const faces = [...css.matchAll(/@font-face\s*\{\s*font-family:\s*"([^"]+)"/g)].map((m) => m[1]);
    expect(faces).toEqual(["Geist", "Geist Mono"]);
    expect(css).not.toMatch(/Inter\b|JetBrains/);
  });
});
