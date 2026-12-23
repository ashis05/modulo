import { readFileSync } from "node:fs";
import { Tooltip } from "radix-ui";
import { createElement } from "react";
import { renderToStaticMarkup } from "react-dom/server";
import { describe, expect, it } from "vitest";
import {
  connectionString,
  connectionUrl,
  toolsFor,
  tunnelCommand,
  windowIsOpen,
} from "../src/web/components/ConnectTools";
import { DbToolsHelp } from "../src/web/components/DbToolsHelp";
import { ApiFailure } from "../src/web/lib/errors";
import { accessErrorMessage } from "../src/web/lib/queries";

const src = (p: string) => readFileSync(new URL(`../src/web/${p}`, import.meta.url), "utf8");

describe("a password stays in component memory", () => {
  const files = [
    "lib/dbcredential.ts",
    "components/ConnectDialog.tsx",
    "components/ConnectTools.ts",
    "components/DbToolsHelp.tsx",
    "components/DbAccessList.tsx",
    "routes/DatabaseConnect.tsx",
  ];
  it("no storage, cookies, indexedDB, logging or analytics in the desktop files", () => {
    for (const f of files) {
      const code = src(f).replace(/\/\/.*$/gm, "");
      expect(code, f).not.toMatch(
        /localStorage|sessionStorage|document\.cookie|indexedDB|console\./,
      );
    }
  });
  it("the dialog does not use a mutation (its variables would be cached) or the query cache for the password", () => {
    const code = src("components/ConnectDialog.tsx").replace(/\/\/.*$/gm, "");
    expect(code).not.toMatch(/useMutation|setQueryData|setQueriesData/);
    // The password only goes into the dialog's own state, which is cleared on close.
    expect(code).toMatch(/setShown\(null\)/);
  });
  it("no query function returns or stores a password", () => {
    const q = src("lib/queries.ts");
    const block = q.slice(q.indexOf("// dbaccess ---"));
    expect(block).not.toMatch(/password"?\s*:/i);
  });
});

describe("tool fields", () => {
  const pg = { kind: "postgres", user: "ix_a1b2c3d4e5f6", database: "app", port: 15432 } as const;
  it("never contain the password, only the saved marker", () => {
    for (const t of toolsFor(pg)) {
      for (const f of t.fields ?? []) {
        if (f.saved) expect(f.value).toBeUndefined();
      }
      expect(t.command ?? "").not.toMatch(/:[^@/"]+@/);
    }
  });
  it("covers the tools the connect panel promises", () => {
    expect(toolsFor(pg).map((t) => t.name)).toEqual([
      "psql",
      "DBeaver",
      "DataGrip",
      "TablePlus",
      "pgAdmin",
    ]);
    expect(toolsFor({ ...pg, kind: "redis", port: 16379 }).map((t) => t.name)).toEqual([
      "redis-cli",
      "RedisInsight",
      "TablePlus",
    ]);
  });
  it("builds the tunnel command and strings", () => {
    expect(tunnelCommand("dbg-x.platform.test", 15432)).toBe(
      "cloudflared access tcp --hostname dbg-x.platform.test --url 127.0.0.1:15432",
    );
    expect(connectionUrl(pg)).toBe(
      "postgresql://ix_a1b2c3d4e5f6@127.0.0.1:15432/app?sslmode=disable",
    );
    expect(connectionString(pg, "PW")).toContain("ix_a1b2c3d4e5f6:PW@");
  });
});

describe("the tutorial", () => {
  const html = renderToStaticMarkup(
    createElement(
      Tooltip.Provider,
      null,
      createElement(DbToolsHelp, {
        kind: "postgres",
        email: "me@example.com",
        gatewayHost: "dbg-abc.platform.test",
        port: 15432,
        user: "ix_a1b2c3d4e5f6",
        database: "app",
      }),
    ),
  );
  it("has the real host, the user's email and the plain explanations", () => {
    expect(html).toContain(
      "cloudflared access tcp --hostname dbg-abc.platform.test --url 127.0.0.1:15432",
    );
    expect(html).toContain("me@example.com");
    expect(html).toContain("one-time code");
    expect(html).toContain("connection to server was lost");
    expect(html).toContain("Next time");
    expect(html).toContain("If it doesn&#x27;t work");
    expect(html).toContain("developers.cloudflare.com");
  });
  it("does not promise a number of hours for the code", () => {
    expect(html).not.toMatch(/every \d+ hours?|after \d+ hours?|\d+ hours? later/i);
  });
});

describe("the tunnel command waits for a window that is really open", () => {
  const render = (windowOpen?: boolean) =>
    renderToStaticMarkup(
      createElement(
        Tooltip.Provider,
        null,
        createElement(DbToolsHelp, {
          kind: "postgres",
          email: "me@example.com",
          gatewayHost: "dbg-abc.platform.test",
          port: 15432,
          user: "ix_a1b2c3d4e5f6",
          database: "app",
          windowOpen,
        }),
      ),
    );
  const cmd = "cloudflared access tcp --hostname dbg-abc.platform.test";
  it("shows the command only when the window is open", () => {
    expect(render(true)).toContain(cmd);
    expect(render(false)).not.toContain(cmd);
    expect(render(false)).toContain("Open access first");
  });
  it("tells what 'websocket: bad handshake' means", () => {
    expect(render(true)).toContain("websocket: bad handshake");
  });
  it("counts only status open as ready (a failed window has opened_at too)", () => {
    expect(windowIsOpen({ status: "open", opened_at: "x" })).toBe(true);
    for (const status of ["requested", "failed", "closed"] as const) {
      expect(windowIsOpen({ status, opened_at: "2026-12-08T00:00:00Z" })).toBe(false);
    }
    expect(windowIsOpen(null)).toBe(false);
  });
});

describe("accessErrorMessage", () => {
  const f = (status: number, code: string, body: Record<string, unknown> = {}) =>
    accessErrorMessage(new ApiFailure(status, code, body));
  it("gives plain words for each code of 6.25", () => {
    for (const [s, c] of [
      [503, "not_configured"],
      [503, "agent_key_missing"],
      [409, "login_not_ready"],
      [409, "not_ready"],
      [409, "key_changed"],
      [409, "removing"],
    ] as const) {
      const m = f(s, c);
      expect(m).not.toBe(c);
      expect(m.length).toBeGreaterThan(20);
    }
    expect(f(403, "forbidden", { needs: "admin" })).toBe("That needs the admin role.");
  });
});
