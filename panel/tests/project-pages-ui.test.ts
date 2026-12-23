import { readFileSync } from "node:fs";
import { join } from "node:path";
import { describe, expect, it } from "vitest";
import { LOST_KEY_WARNING } from "../src/web/routes/ProjectBackups";

const web = join(__dirname, "../src/web");
const read = (p: string) => readFileSync(join(web, p), "utf8");

// Pages that sit in the shell's page column inside the .pg scope.
const PG_PAGES = [
  "ProjectOverview",
  "ProjectBackups",
  "Members",
  "AuditLog",
  "CfAccounts",
  "ProjectSettings",
  "NewProject",
  "NewApp",
  "Access",
  "PlatformOverview",
  "PlatformBackups",
];

describe("project and platform pages", () => {
  it.each(PG_PAGES)("%s sits in the .pg scope and has no nested <main>", (name) => {
    const src = read(`routes/${name}.tsx`);
    expect(src).toContain('className="pg"');
    expect(src).not.toContain("<main");
  });

  it("uses the shell PageHeader with an eyebrow label on every page", () => {
    for (const name of [...PG_PAGES, "Projects", "Account"]) {
      expect(read(`routes/${name}.tsx`), name).toMatch(/label[=:]/);
    }
  });

  it("keeps the lost-key warning wording exactly", () => {
    expect(LOST_KEY_WARNING).toBe(
      "If you lose this private key, every backup made with it is lost for good. modulo cannot decrypt your backups and cannot recover the key. Keep the key somewhere safe and apart from this account.",
    );
  });

  it("restyles the members list and the audit log as lists with filters", () => {
    expect(read("routes/Members.tsx")).toContain("pg-row members");
    expect(read("routes/Members.tsx")).toContain("HoldButton");
    const audit = read("routes/AuditLog.tsx");
    expect(audit).toContain("pg-row audit");
    expect(audit).toContain("Filter events");
  });

  it("deleting a project still needs the typed slug", () => {
    const src = read("routes/ProjectSettings.tsx");
    expect(src).toContain("disabled={typed !== slug}");
    expect(src).toContain("to confirm");
  });

  it("boxes use --r-card, which is 6px", () => {
    const css = read("styles/pages.css");
    expect(css).toMatch(/\.pg-panel \{[^}]*border-radius: var\(--r-card\)/s);
    expect(css).toMatch(/\.pg-setsec \{[^}]*border-radius: var\(--r-card\)/s);
    expect(css).not.toMatch(/border-radius: 6px/);
    expect(read("styles/tokens.css")).toMatch(/--r-card: 6px;/);
  });

  it("pages.css names no external host", () => {
    expect(read("styles/pages.css")).not.toMatch(/https?:\/\//);
  });
});

describe("members role matrix alignment", () => {
  it("ticks are centred blocks in equal columns under centred headers", () => {
    const css = readFileSync(join(__dirname, "../src/web/styles/pages.css"), "utf8");
    expect(css).toMatch(/\.pg-mx\s*\{\s*table-layout: fixed/);
    expect(css).toMatch(/\.pg-mx td svg\s*\{[^}]*display: block;[^}]*margin: 0 auto/);
  });
});

describe("database connect page", () => {
  it("has no max-width cap on its text blocks", () => {
    const dir = join(__dirname, "../src/web/styles");
    const css = readFileSync(join(dir, "db-browser.css"), "utf8");
    expect(css).not.toMatch(/\.cx \.cx-stack\s*\{[^}]*max-width/);
    expect(readFileSync(join(dir, "connect.css"), "utf8")).not.toMatch(/\.cx-card\s*\{/);
    expect(readFileSync(join(dir, "connect.css"), "utf8")).toMatch(
      /\.cmd\s*\{[^}]*overflow-x: auto/,
    );
  });
});
