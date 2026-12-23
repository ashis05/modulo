import { readFileSync } from "node:fs";
import { createElement } from "react";
import { renderToStaticMarkup } from "react-dom/server";
import { describe, expect, it, vi } from "vitest";

vi.mock("@tanstack/react-router", () => ({
  Link: ({ children, className, to }: { children: unknown; className?: string; to: string }) =>
    createElement("a", { className, href: to }, children as never),
}));

import { cellText, isNumericType } from "../src/web/lib/cellText";
import { CONSOLE_HANDOFF_KEY, putConsoleSql, takeConsoleSql } from "../src/web/lib/consoleSql";
import { buildFilters, FILTER_OPS, MAX_FILTERS, needsValue } from "../src/web/lib/filters";
import { highlightSql, lineCount } from "../src/web/lib/sqlHighlight";
import { ResultView } from "../src/web/routes/DatabaseConsole";

const web = (p: string) => readFileSync(new URL(`../src/web/${p}`, import.meta.url), "utf8");

class Store {
  m = new Map<string, string>();
  getItem = (k: string) => this.m.get(k) ?? null;
  setItem = (k: string, v: string) => void this.m.set(k, v);
  removeItem = (k: string) => void this.m.delete(k);
}

describe("the console hand-off from Tables", () => {
  it("is read once and then gone", () => {
    const st = new Store();
    putConsoleSql("SELECT 1;", st);
    expect(st.m.has(CONSOLE_HANDOFF_KEY)).toBe(true);
    expect(takeConsoleSql(st)).toBe("SELECT 1;");
    expect(takeConsoleSql(st)).toBeNull();
  });

  it("fills the editor and never runs the SQL", () => {
    const src = web("routes/DatabaseConsole.tsx");
    // exactly one place takes it, on mount
    expect(src.match(/takeConsoleSql\(/g)).toHaveLength(1);
    const effect = /const handoff = useRef[\s\S]*?\}, \[\]\);/.exec(src)?.[0] ?? "";
    expect(effect).toContain("takeConsoleSql()");
    expect(effect).toContain("setSql(text)");
    // the effect only sets the editor's text: it does not submit, plan or send anything
    expect(effect).not.toMatch(/submit|planRun|run\.run|send\(|\.run\(/);
  });

  it("the write path is the one it was: the same request ops and confirmations", () => {
    const src = web("routes/DatabaseConsole.tsx");
    expect(src).toContain('op: "pg.exec"');
    expect(src).toContain('confirm: plan.needsName ? "typed" : "simple"');
    expect(src).toContain('op: "pg.query"');
    expect(src).toContain("maxRows: MAX_ROWS");
    expect(src).toContain("ConfirmWrite");
  });
});

describe("console results use the Tables grid, read-only", () => {
  const rows = (n: number) =>
    Array.from({ length: n }, (_, i) => [
      { v: String(i) },
      { v: `<img src=x onerror=alert(${i})>` },
    ]);
  const state = (n: number, over: object = {}) =>
    ({
      phase: "done",
      wallMs: 5,
      result: {
        ms: 7,
        columns: [
          { name: "id", type: "int4" },
          { name: "title", type: "text" },
        ],
        rows: rows(n),
        row_count: n,
        ...over,
      },
    }) as never;
  const html = (s: never) =>
    renderToStaticMarkup(createElement(ResultView, { state: s, wrote: false }));

  it("renders a grid with aria-readonly, a count line and Export CSV only", () => {
    const out = html(state(3));
    expect(out).toContain('role="grid"');
    expect(out).toContain('aria-readonly="true"');
    expect(out).toContain("3 rows");
    expect(out).toContain("Export CSV");
    expect(out).toContain("not editable");
    expect(out).not.toContain('type="checkbox"'); // no selection, so no bulk actions
    expect(out).not.toContain("Duplicate");
    expect(out).not.toContain("Delete");
  });

  it("escapes cell text and leaves the cut to the grid", () => {
    const out = html(state(2));
    expect(out).not.toContain("<img");
    expect(out).toContain("&lt;img");
  });

  it("windows a 1000-row answer: far fewer rows in the DOM than rows", () => {
    const out = html(state(1000));
    expect(out).toContain("1,000 rows");
    expect((out.match(/<tr/g) ?? []).length).toBeLessThan(120);
  });

  it("a command with no columns is one status line, a query with no rows is the empty card", () => {
    const cmd = html(state(0, { columns: undefined, rows: undefined, command: "UPDATE 3" }));
    expect(cmd).toContain("UPDATE 3");
    expect(cmd).not.toContain('role="grid"');
    const none = html(state(0));
    expect(none).toContain("No rows returned");
  });

  it("a failed statement is an error card with the code, as text", () => {
    const out = html({
      phase: "done",
      wallMs: 1,
      result: { ms: 1, error: { sqlstate: "42P01", message: 'relation "<x>" does not exist' } },
    } as never);
    expect(out).toContain("errp");
    expect(out).toContain("42P01");
    expect(out).toContain("&lt;x&gt;");
  });

  it("DataGrid and FilterBar are gone", () => {
    for (const f of ["components/DataGrid.tsx", "components/FilterBar.tsx"]) {
      expect(() => web(f)).toThrow();
    }
    for (const f of [
      "routes/DatabaseConsole.tsx",
      "routes/RedisKeys.tsx",
      "components/GridSheet.tsx",
      "components/QueryBar.tsx",
      "lib/gridModel.ts",
      "lib/queryModel.ts",
      "lib/tablePrefs.ts",
    ]) {
      expect(web(f)).not.toMatch(/components\/DataGrid|\.\/DataGrid|FilterBar/);
    }
  });
});

describe("cell text and filter helpers", () => {
  it("cell text and numeric types", () => {
    expect(cellText({})).toEqual({ text: "NULL", kind: "null" });
    expect(cellText({ v: "x", b: true }).kind).toBe("binary");
    expect(cellText({ v: "x" }).kind).toBe("text");
    expect(isNumericType("int8")).toBe(true);
    expect(isNumericType("_numeric")).toBe(true);
    expect(isNumericType("text")).toBe(false);
  });
  it("filter limits and rows", () => {
    expect(MAX_FILTERS).toBe(10);
    expect(FILTER_OPS).toHaveLength(11);
    expect(needsValue("is_null")).toBe(false);
    expect(buildFilters([{ id: 1, column: "a", op: "eq", value: "1" }])).toEqual([
      { column: "a", op: "eq", value: "1" },
    ]);
  });
});

describe("the editor's colours", () => {
  it("tokens join back to the source, and are text, never HTML", () => {
    const sql = "-- hi\nSELECT now(), 'a<b' FROM t WHERE n > 10;";
    const toks = highlightSql(sql);
    expect(toks.map((t) => t.text).join("")).toBe(sql);
    expect(toks.find((t) => t.text === "SELECT")?.cls).toBe("k");
    expect(toks.find((t) => t.text === "now")?.cls).toBe("fn");
    expect(toks.find((t) => t.text === "'a<b'")?.cls).toBe("sq");
    expect(toks.find((t) => t.text === "10")?.cls).toBe("nn");
    expect(toks[0]).toEqual({ text: "-- hi", cls: "cm" });
    expect(lineCount("a\nb\nc")).toBe(3);
  });
});

describe("Tables is full bleed", () => {
  const css = web("styles/db-browser.css");
  it("pins the page between the navbar and the bottom while mounted", () => {
    expect(web("routes/DatabaseTables.tsx")).toContain('classList.add("tables-full")');
    expect(web("routes/DatabaseTables.tsx")).toContain('classList.remove("tables-full")');
    const rule = /body\.tables-full main\.page \{[^}]*\}/.exec(css)?.[0] ?? "";
    expect(rule).toContain("position: fixed");
    expect(rule).toContain("top: 76px");
    expect(rule).toContain("bottom: 20px");
    expect(rule).toContain("left: calc(var(--sw) + 28px)");
    expect(rule).toContain("padding: 0");
  });
  it("the grid fills the frame; the guessed clamp height is gone", () => {
    expect(css).not.toContain("clamp(480px");
    expect(/\.tbx \{[^}]*flex: 1;/.test(css)).toBe(true);
  });
  it("the Tables route opens the console and the sidebar folds on Tables", () => {
    const d = web("routes/DatabaseDetail.tsx");
    expect(d).toContain("onOpenConsole={onOpenConsole}");
    expect(d).toContain('to: "/projects/$slug/databases/$db/console"');
    expect(web("components/Sidebars.tsx")).toContain("autoCollapse={onTables}");
    expect(web("components/Sidebar.tsx")).toContain("sidebar.leaveTables()");
  });
});

describe("the database pages carry no inline styles, no glass, no external hosts", () => {
  const files = [
    "routes/DatabaseConsole.tsx",
    "routes/DatabaseTables.tsx",
    "routes/DatabaseConnect.tsx",
    "routes/DatabaseAccess.tsx",
    "routes/DatabaseBackups.tsx",
    "routes/DatabaseObs.tsx",
    "routes/Databases.tsx",
    "routes/RedisKeys.tsx",
    "components/DatabaseCard.tsx",
    "components/DatabaseDump.tsx",
    "components/DbAccessList.tsx",
    "components/BackupList.tsx",
    "components/SqlEditor.tsx",
    "components/GridSheet.tsx",
  ];
  for (const f of files) {
    it(f, () => {
      const src = web(f);
      expect(src).not.toMatch(/\sstyle=\{/);
      expect(src).not.toMatch(/dangerouslySetInnerHTML/);
      expect(src).not.toMatch(/https?:\/\//);
    });
  }
  it("db-browser.css has no blur and no external url()", () => {
    const css = web("styles/db-browser.css");
    expect(css).not.toMatch(/backdrop-filter|blur\(/);
    expect(css).not.toMatch(/url\(\s*["']?https?:/);
  });
  it("the project's list says modulo.yml", () => {
    expect(web("components/DatabaseCard.tsx")).toContain("created by modulo.yml");
  });
});
