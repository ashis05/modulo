import { readFileSync } from "node:fs";
import { join } from "node:path";
import { createElement } from "react";
import { renderToStaticMarkup } from "react-dom/server";
import { describe, expect, it } from "vitest";
import { InheritedVars } from "../src/web/components/EnvTable";
import { SideSheet } from "../src/web/components/SideSheet";
import { OWNER } from "./owner-scan";

const web = join(__dirname, "../src/web");
const src = (f: string) => readFileSync(join(web, f), "utf8");

const sheet = (open: boolean) =>
  renderToStaticMarkup(
    createElement(
      SideSheet,
      { open, onOpenChange: () => {}, title: "Add a variable", description: "Sealed." },
      createElement("input", { "aria-label": "Name" }),
    ),
  );

describe("SideSheet", () => {
  it("renders nothing while closed", () => {
    expect(sheet(false)).toBe("");
  });
  it("is a labelled dialog with a close button (the portal only mounts in a browser)", () => {
    const f = src("components/SideSheet.tsx");
    expect(f).toContain("D.Title");
    expect(f).toContain('aria-label="Close"');
    expect(f).toContain('className="sheet"');
  });
  it("is Radix Dialog (focus trap, Esc, backdrop, focus return) and has no inline style", () => {
    const f = src("components/SideSheet.tsx");
    expect(f).toContain('from "radix-ui"');
    expect(f).toContain("D.Overlay");
    expect(f).not.toMatch(/\bstyle\s*=/);
    // Radix returns focus to the element that opened it when the controlled sheet closes.
    expect(f).not.toContain("onCloseAutoFocus");
  });
  it("slides with motion tokens and honours reduced motion", () => {
    const c = src("styles/sheet.css");
    expect(c).toContain("prefers-reduced-motion: no-preference");
    expect(c).toContain("var(--d-base)");
    expect(c).toContain("var(--ease-out)");
    expect(c).toContain("translateX");
  });
  it("the env page and project settings use the sheet for add and paste", () => {
    const e = src("components/EnvTable.tsx");
    expect(e.match(/<SideSheet/g)?.length).toBe(2);
    expect(src("routes/ProjectSettings.tsx")).toContain("Shared variables");
  });
});

describe("shared variables on the app page", () => {
  it("lists names and the overridden mark, never a value", () => {
    const rows = [
      { key: "LOG_LEVEL", value: "SECRET-1" },
      { key: "API_URL", sealedValue: "SECRET-2" },
    ];
    const h = renderToStaticMarkup(
      createElement(InheritedVars, { rows, overridden: new Set(["API_URL"]) }),
    );
    expect(h).toContain("From project");
    expect(h).toContain("LOG_LEVEL");
    expect(h).toContain("API_URL");
    expect(h).toContain("overridden");
    expect(h).not.toContain("SECRET");
  });
});

describe("Domains page", () => {
  it("hard-codes no host", () => {
    const d = src("routes/Domains.tsx");
    expect(d).not.toMatch(OWNER);
    expect(d).toContain("data.defaultHostname");
  });
});
