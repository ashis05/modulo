import { readFileSync } from "node:fs";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { Tooltip } from "radix-ui";
import { createElement } from "react";
import { renderToStaticMarkup } from "react-dom/server";
import { describe, expect, it, vi } from "vitest";

vi.mock("@tanstack/react-router", () => ({
  Link: ({ children, className, to }: { children: unknown; className?: string; to: string }) =>
    createElement("a", { className, href: to }, children as never),
}));

import { DatabaseDump, DumpState } from "../src/web/components/DatabaseDump";
import { dumpFailure, dumpFileUrl, dumpRequestError, TERMINAL } from "../src/web/lib/dumps";
import { ApiFailure } from "../src/web/lib/errors";
import { DbSectionView } from "../src/web/routes/DatabaseDetail";

const meta = {
  name: "main",
  kind: "postgres",
  version: "18",
  status: "ready",
  readOnlyGuard: false,
} as const;

// The dump button is built by the section route (DatabaseSection) and handed to the pages that
// show it, Tables and Backups. Backups renders its header while loading, so it works statically.
const backups = (dump?: unknown) =>
  renderToStaticMarkup(
    createElement(
      QueryClientProvider,
      { client: new QueryClient() },
      createElement(
        Tooltip.Provider,
        null,
        createElement(DbSectionView, {
          section: "backups",
          slug: "demo",
          db: "main",
          meta,
          allowed: true,
          canWrite: false,
          canLogs: false,
          dump: dump as never,
        }),
      ),
    ),
  );

describe("the dump button", () => {
  it("is in the Backups header when the section view is given it, and absent otherwise", () => {
    const btn = createElement(DatabaseDump, { slug: "demo", db: "main" });
    expect(backups(btn)).toContain("Download SQL dump");
    expect(backups()).not.toContain("SQL dump");
  });

  it("the page never decides permissions itself: the button needs database.dump, a ready Postgres", () => {
    const src = readFileSync(
      new URL("../src/web/routes/DatabaseDetail.tsx", import.meta.url),
      "utf8",
    );
    expect(src).toContain('access.can("database.dump")');
    expect(src).toContain('meta.data.kind === "postgres"');
    expect(src).toContain('meta.data.status === "ready"');
    expect(src).not.toMatch(/role\s*===?\s*["'](admin|owner)["']/);
  });

  it("renders alone with a closed dialog", () => {
    const out = renderToStaticMarkup(
      createElement(
        QueryClientProvider,
        { client: new QueryClient() },
        createElement(DatabaseDump, { slug: "p", db: "main" }),
      ),
    );
    expect(out).toContain("Download SQL dump");
    expect(out).not.toContain("not encrypted"); // the dialog opens on click
  });

  it("opens its status bar under the button, with no inline style", () => {
    const src = readFileSync(
      new URL("../src/web/components/DatabaseDump.tsx", import.meta.url),
      "utf8",
    );
    expect(src).not.toMatch(/style=/);
  });
});

describe("the dump states", () => {
  const state = (data: Parameters<typeof DumpState>[0]["data"], err?: unknown) =>
    renderToStaticMarkup(
      createElement(DumpState, {
        slug: "p",
        db: "main",
        dump: { id: "i-1", token: "T".repeat(43) },
        data,
        err,
      }),
    );

  it("progress, then a Download link that is a plain navigation", () => {
    expect(state({ status: "running", expiresAt: null, bytes: null, errorCode: null })).toContain(
      "Making the dump",
    );
    const ready = state({
      status: "ready",
      expiresAt: "2026-12-10T12:00:00.000Z",
      bytes: 5 * 1024 * 1024,
      errorCode: null,
    });
    expect(ready).toContain("5.0 MB compressed");
    expect(ready).toContain("works");
    expect(ready).toContain(
      'href="/api/projects/p/databases/main/dumps/i-1/file?t=' + "T".repeat(43) + '"',
    );
    expect(ready).toContain("download");
  });

  it("the file URL is escaped and has no other query", () => {
    expect(dumpFileUrl("a b", "m/n", "id", "t+/=")).toBe(
      "/api/projects/a%20b/databases/m%2Fn/dumps/id/file?t=t%2B%2F%3D",
    );
  });

  it("every failure code has a fixed sentence and over-limit points to project backups", () => {
    expect(dumpFailure("too_large", "failed")).toMatch(/project backups/);
    expect(dumpFailure("panel_restarted", "expired")).toMatch(/Make a new dump/);
    expect(dumpFailure("rls_forced", "failed")).toMatch(/NO FORCE ROW LEVEL SECURITY/);
    // An unknown code (or agent text) is never shown.
    expect(dumpFailure("select * from secrets", "failed")).toBe(
      "The dump failed. Try again in a moment.",
    );
    expect(dumpFailure(null, "expired")).toBe("The link expired. Make a new dump.");
    const out = state({
      status: "failed",
      expiresAt: null,
      bytes: null,
      errorCode: "select * from secrets",
    });
    expect(out).not.toContain("secrets");
  });

  it("request errors map to sentences", () => {
    expect(dumpRequestError(new ApiFailure(409, "busy", {}))).toMatch(/already running/);
    expect(dumpRequestError(new Error("x"))).toBeNull();
  });

  it("terminal states stop polling", () => {
    for (const s of ["done", "failed", "expired"] as const) expect(TERMINAL.has(s)).toBe(true);
    expect(TERMINAL.has("ready")).toBe(false);
  });

  it("the download goes through a link, never fetch or a blob in the page", () => {
    for (const f of ["../src/web/components/DatabaseDump.tsx", "../src/web/lib/dumps.ts"]) {
      const src = readFileSync(new URL(f, import.meta.url), "utf8");
      expect(src).not.toMatch(/\bfetch\(/);
      expect(src).not.toMatch(/createObjectURL|\.blob\(\)/);
    }
  });
});
