import { readFileSync } from "node:fs";
import { join } from "node:path";
import type { DbCell } from "@shared/contracts";
import { createElement } from "react";
import { renderToStaticMarkup } from "react-dom/server";
import { describe, expect, it } from "vitest";
import { GridSheet } from "../src/web/components/GridSheet";
import { filterTables, groupBySchema, TableRail } from "../src/web/components/TableRail";

const web = join(__dirname, "../src/web");
const src = (f: string) => readFileSync(join(web, f), "utf8");
const FILES = [
  "components/GridSheet.tsx",
  "components/TableRail.tsx",
  "components/QueryBar.tsx",
  "routes/DatabaseTables.tsx",
];

describe("Tables page static rules", () => {
  it("GridSheet renders no HTML from data", () => {
    for (const f of FILES) expect(src(f), f).not.toMatch(/dangerouslySetInnerHTML|innerHTML/);
  });
  it("no inline style attributes and no external hosts", () => {
    for (const f of FILES) {
      expect(src(f), f).not.toMatch(/\bstyle\s*=/);
      expect(src(f), f).not.toMatch(/https?:\/\//);
    }
  });
  it("the grid and the page keep out of the glass layer", () => {
    for (const f of FILES) expect(src(f), f).not.toMatch(/glass|backdrop/i);
  });
  it("the page never reads secrets or puts SQL in the URL", () => {
    const page = src("routes/DatabaseTables.tsx");
    expect(page).not.toMatch(/location\.(hash|search)|history\.|navigate\(/);
  });
});

const cols = [
  { name: "id", type: "int4" },
  { name: "title", type: "text" },
];
const cell = (v?: string): DbCell => (v === undefined ? {} : { v });
const rows = [
  [cell("1"), cell("<img src=x onerror=alert(1)>")],
  [cell("2"), cell()],
];
const render = (extra: Record<string, unknown> = {}) =>
  renderToStaticMarkup(
    createElement(GridSheet, {
      label: "Rows of public.posts",
      columns: cols,
      rows,
      keyColumns: ["id"],
      ...extra,
    }),
  );

describe("GridSheet markup", () => {
  it("is a grid with aria row and column counts, and escapes cell text", () => {
    const html = render({ totalRows: 2 });
    expect(html).toContain('role="grid"');
    expect(html).toContain('aria-readonly="true"');
    expect(html).toContain('aria-rowcount="3"');
    expect(html).toContain('aria-colcount="3"');
    expect(html).toContain("&lt;img src=x onerror=alert(1)&gt;");
    expect(html).not.toContain("<img");
    expect(html).toContain('aria-rowindex="2"');
    expect(html).toContain('class="null"');
  });
  it("uses one roving tab stop", () => {
    const html = render();
    expect(html.match(/tabindex="0"/g)).toHaveLength(1);
  });
  it("shows the key marker and sort state on the header", () => {
    const html = render({ sort: [{ column: "title", dir: "desc" }] });
    expect(html).toContain('aria-sort="descending"');
    expect(html).toContain("primary key");
  });
  it("only renders the bulk bar when it is selectable", () => {
    expect(render()).not.toContain("Bulk actions");
    const html = render({ selection: new Set(["1"]), onSelectionChange: () => {} });
    expect(html).toContain("Bulk actions");
    expect(html).toContain("Export CSV");
    expect(html).toContain("1 selected");
    expect(html).not.toMatch(/Duplicate|Delete/);
  });
});

describe("TableRail", () => {
  const tables = [
    { schema: "public", name: "posts", kind: "table", rows: 1200, columns: [] },
    { schema: "public", name: "v_posts", kind: "view", columns: [] },
    { schema: "audit", name: "log", kind: "table", columns: [] },
  ];
  it("groups by schema and filters on name or schema.name", () => {
    expect(groupBySchema(tables).map(([s]) => s)).toEqual(["public", "audit"]);
    expect(filterTables(tables, "POST")).toHaveLength(2);
    expect(filterTables(tables, "audit.")).toHaveLength(1);
    expect(filterTables(tables, " ")).toHaveLength(3);
  });
  it("renders the groups and the estimated counts", () => {
    const html = renderToStaticMarkup(
      createElement(TableRail, {
        tables,
        selected: { schema: "public", name: "posts" },
        onPick: () => {},
      }),
    );
    expect(html).toContain("~1,200");
    expect(html).toContain('aria-current="true"');
    expect(html).toContain("3 tables");
    expect(html).toContain("audit");
  });
});
