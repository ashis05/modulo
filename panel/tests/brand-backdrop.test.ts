import { readFileSync } from "node:fs";
import { resolve } from "node:path";
import { describe, expect, it } from "vitest";

const read = (p: string) => readFileSync(resolve(__dirname, "..", p), "utf8");
const css = (name: string) => read(`src/web/styles/${name}`).replace(/\/\*[\s\S]*?\*\//g, "");

describe("shell backdrop is visible", () => {
  it("the body paints nothing: an opaque body covers the z-index -2 backdrop when html has a background", () => {
    const tokens = css("tokens.css");
    expect(tokens).toMatch(/html\s*\{\s*background:\s*var\(--bg-0\);\s*\}/);
    const body = tokens.match(/\nbody\s*\{([^}]*)\}/)?.[1] ?? "";
    expect(body).toMatch(/background:\s*transparent/);
    expect(body).not.toMatch(/background:\s*var\(/);
  });
  it("the backdrop has the carbon-blue washes and the 72px grid", () => {
    const glass = css("glass.css");
    const before = glass.slice(
      glass.indexOf("body.has-backdrop::before"),
      glass.indexOf("body.has-backdrop::after"),
    );
    for (const t of ["--bd-a", "--bd-b", "--bd-c", "--bd-d", "--sweep"])
      expect(before).toContain(`var(${t})`);
    expect(
      before.match(/linear-gradient\((90deg, )?var\(--grid-line\) 1px, transparent 1px\)/g),
    ).toHaveLength(2);
    expect(before).toContain("var(--backdrop-grid-size)");
    expect(css("tokens.css")).toContain("--backdrop-grid-size: 72px");
  });
  it("background-size has one entry per background layer", () => {
    const glass = css("glass.css");
    const before = glass.slice(
      glass.indexOf("body.has-backdrop::before"),
      glass.indexOf("body.has-backdrop::after"),
    );
    const layers = before.match(/\b(radial|linear)-gradient\(/g)?.length ?? 0;
    const sizes = (before.match(/background-size:([^;]*);/)?.[1] ?? "").split(",").length;
    expect(sizes).toBe(layers + 1); // plus the --bg-0 colour layer
  });
});

describe("wordmark", () => {
  const art = read("src/web/lib/brandArt.ts");
  const brand = readFileSync(
    resolve(__dirname, "../../design/brand/modulo/final/wordmark.svg"),
    "utf8",
  );
  const letters = art.match(/WORD_LETTERS =\s*"([^"]*)"/)?.[1] ?? "";
  it("draws all of m, o, d, u, l (7 subpaths: o and d have a counter) and ends in the ensō", () => {
    expect(letters).toBe(brand.match(/ d="([^"]*)"/)?.[1]);
    expect(letters.match(/M/g)).toHaveLength(7);
    const word = read("src/web/components/AuthBrand.tsx");
    expect(word).toContain("<path d={WORD_LETTERS}");
    expect(word).toContain("<path d={ENSO_RING}");
    expect(word).not.toContain("WORD_O");
  });
  it("viewBox and ensō placement match the brand file and cover the last glyph", () => {
    const vb = brand.match(/viewBox="([^"]*)"/)?.[1];
    expect(art).toContain(`WORD_VIEWBOX = "${vb}"`);
    const [x = 0, , w = 0] = (vb as string).split(" ").map(Number);
    const nested = brand.match(/<svg x="([\d.]+)" y="(-?[\d.]+)" width="(\d+)"/);
    expect(art).toContain(
      `x: ${Number(nested?.[1])}, y: ${Number(nested?.[2])}, scale: ${Number(nested?.[3]) / 64}`,
    );
    expect(Number(nested?.[1]) + Number(nested?.[3])).toBeLessThanOrEqual(x + w);
  });
  it("CSS boxes keep the viewBox aspect ratio", () => {
    const ratio = 3611.8 / 840;
    const nb = css("shell.css").match(
      /\.nb-word\s*\{\s*width:\s*([\d.]+)px;\s*height:\s*([\d.]+)px/,
    );
    const si = css("auth.css").match(
      /\.si-word\s*\{\s*width:\s*([\d.]+)px;\s*height:\s*([\d.]+)px/,
    );
    for (const m of [nb, si]) expect(Number(m?.[1]) / Number(m?.[2])).toBeCloseTo(ratio, 1);
  });
});
