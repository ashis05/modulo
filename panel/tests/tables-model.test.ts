import type { DbCell } from "@shared/contracts";
import { describe, expect, it } from "vitest";
import {
  buildSelectSql,
  putConsoleSql,
  quoteIdent,
  sqlString,
  takeConsoleSql,
} from "../src/web/lib/consoleSql";
import {
  cellReadOnlyReason,
  cellView,
  defaultWidth,
  type NavDims,
  type NavState,
  navigate,
  rectOf,
  rectStats,
  rectToTsv,
  rowKey,
  rowSpan,
  tableEditability,
  toCsv,
} from "../src/web/lib/gridModel";
import {
  addFilter,
  countRequest,
  flipSort,
  makeFilter,
  pruneToColumns,
  rowsRequest,
  toggleSort,
} from "../src/web/lib/queryModel";
import {
  loadPrefs,
  loadViews,
  moveColumn,
  parseViews,
  prefsKey,
  type SavedView,
  saveViews,
  upsertView,
  viewsKey,
  visibleColumns,
} from "../src/web/lib/tablePrefs";

const c = (v?: string, x: Partial<DbCell> = {}): DbCell => (v === undefined ? {} : { v, ...x });

describe("cellView", () => {
  it("marks NULL, text, binary and cuts at 200 characters", () => {
    expect(cellView({}).kind).toBe("null");
    expect(cellView(c("a")).text).toBe("a");
    expect(cellView(c("QUJD", { b: true })).kind).toBe("binary");
    const long = cellView(c("x".repeat(250), { t: true }));
    expect(long.cut).toBe(true);
    expect(long.text).toBe(`${"x".repeat(200)}…`);
    expect(long.full.length).toBe(250);
    expect(long.truncated).toBe(true);
  });
});

describe("navigate", () => {
  const d: NavDims = { rows: 5, cols: 3, page: 2, readOnly: true };
  const at = (r: number, cc: number, anchor: NavState["anchor"] = null): NavState => ({
    active: { r, c: cc },
    anchor,
  });
  const key = (k: string, o: { shift?: boolean; ctrl?: boolean } = {}) => ({
    key: k,
    shift: !!o.shift,
    ctrl: !!o.ctrl,
  });

  it("moves with arrows and clamps at the edges", () => {
    expect(navigate(at(0, 0), key("ArrowDown"), d).state.active).toEqual({ r: 1, c: 0 });
    expect(navigate(at(4, 2), key("ArrowDown"), d).state.active).toEqual({ r: 4, c: 2 });
    expect(navigate(at(0, 0), key("ArrowLeft"), d).state.active).toEqual({ r: 0, c: 0 });
    expect(navigate(at(0, 1), key("ArrowUp"), d).state.active).toEqual({ r: -1, c: 1 });
    expect(navigate(at(-1, 1), key("ArrowUp"), d).state.active).toEqual({ r: -1, c: 1 });
  });
  it("Home, End, Ctrl+Home, Ctrl+End, PageUp, PageDown", () => {
    expect(navigate(at(2, 1), key("Home"), d).state.active).toEqual({ r: 2, c: 0 });
    expect(navigate(at(2, 1), key("End"), d).state.active).toEqual({ r: 2, c: 2 });
    expect(navigate(at(2, 1), key("Home", { ctrl: true }), d).state.active).toEqual({ r: 0, c: 0 });
    expect(navigate(at(2, 1), key("End", { ctrl: true }), d).state.active).toEqual({ r: 4, c: 2 });
    expect(navigate(at(1, 1), key("PageDown"), d).state.active).toEqual({ r: 3, c: 1 });
    expect(navigate(at(1, 1), key("PageUp"), d).state.active).toEqual({ r: 0, c: 1 });
  });
  it("Shift extends a range, a plain move drops it, Escape clears it", () => {
    const ext = navigate(at(1, 1), key("ArrowDown", { shift: true }), d).state;
    expect(ext.anchor).toEqual({ r: 1, c: 1 });
    expect(rectOf(ext)).toEqual({ r1: 1, r2: 2, c1: 1, c2: 1 });
    expect(navigate(ext, key("ArrowRight"), d).state.anchor).toBeNull();
    expect(navigate(ext, key("Escape"), d).state.anchor).toBeNull();
    expect(navigate(at(1, 1), key("Escape"), d).handled).toBe(false);
  });
  it("Tab is not handled, so focus leaves the grid", () => {
    expect(navigate(at(1, 1), key("Tab"), d).handled).toBe(false);
  });
  it("Space, Enter, Shift+Enter, copy and header Enter give actions", () => {
    expect(navigate(at(1, 1), key(" "), d).action).toBe("toggle-row");
    expect(navigate(at(1, 1), key(" ", { shift: true }), d).action).toBe("select-rows");
    expect(navigate(at(1, 1), key("Enter"), d).action).toBe("inspect");
    expect(navigate(at(1, 1), key("Enter"), { ...d, readOnly: false }).action).toBe("edit");
    expect(
      navigate(at(1, 1), key("Enter", { shift: true }), { ...d, readOnly: false }).action,
    ).toBe("inspect");
    expect(navigate(at(1, 1), key("c", { ctrl: true }), d).action).toBe("copy");
    expect(navigate(at(-1, 1), key("Enter"), d).action).toBe("sort");
    expect(navigate(at(-1, 1), key(" "), d).handled).toBe(false);
  });
  it("an empty page stays on the header", () => {
    expect(navigate(at(-1, 0), key("ArrowDown"), { ...d, rows: 0 }).state.active.r).toBe(-1);
  });
});

describe("selection and text out", () => {
  it("rowSpan is inclusive in either direction", () => {
    expect(rowSpan(2, 4)).toEqual([2, 3, 4]);
    expect(rowSpan(4, 2)).toEqual([2, 3, 4]);
    expect(rowSpan(null, 3)).toEqual([3]);
  });
  const rows = [
    [c("1"), c("a\tb"), {}],
    [c("2"), c('say "hi"'), c("x")],
  ];
  it("TSV quotes tabs, newlines and quotes; NULL is empty", () => {
    expect(rectToTsv(rows, { r1: 0, r2: 1, c1: 0, c2: 2 })).toBe('1\t"a\tb"\t\n2\t"say ""hi"""\tx');
  });
  it("CSV escapes commas, quotes, CR and LF, and leaves formulas alone", () => {
    const csv = toCsv(
      [{ name: "id" }, { name: "n,ame" }],
      [
        [c("1"), c('a,"b"\nc')],
        [c("=1+1"), {}],
      ],
    );
    expect(csv).toBe('id,"n,ame"\r\n1,"a,""b""\nc"\r\n=1+1,\r\n');
  });
  it("stats sum numeric cells only", () => {
    const st = rectStats(
      [
        [c("2"), c("x")],
        [c("4"), c("y")],
      ],
      [
        { name: "a", type: "int4" },
        { name: "b", type: "text" },
      ],
      { r1: 0, r2: 1, c1: 0, c2: 1 },
    );
    expect(st).toEqual({ count: 4, numeric: 2, sum: 6, avg: 3 });
  });
  it("rowKey uses key values, else the position", () => {
    expect(rowKey([c("7"), c("x")], [0], 3)).toBe("7");
    expect(rowKey([c("7"), c("x")], [], 3)).toBe("#3");
    expect(rowKey([c("7"), c("x")], [0, 1], 3)).toBe("7\u001fx");
  });
  it("default widths are clamped", () => {
    expect(defaultWidth({ name: "id", type: "uuid" }, true)).toBe(270);
    expect(defaultWidth({ name: "n".repeat(100), type: "int4" }, false)).toBe(640);
  });
});

describe("read-only rules", () => {
  const cols = [{ name: "id" }, { name: "x" }];
  it("tables with a key are editable; views, no key and hidden key are not", () => {
    expect(tableEditability({ kind: "table", primary_key: ["id"] }, cols).editable).toBe(true);
    expect(tableEditability({ kind: "partitioned", primary_key: ["id"] }, cols).editable).toBe(
      true,
    );
    expect(tableEditability({ kind: "view", primary_key: ["id"] }, cols).editable).toBe(false);
    expect(tableEditability({ kind: "table", primary_key: [] }, cols).editable).toBe(false);
    expect(tableEditability({ kind: "table" }, cols).editable).toBe(false);
    expect(tableEditability({ kind: "table", primary_key: ["gone"] }, cols).editable).toBe(false);
  });
  it("key, truncated and binary cells are read-only", () => {
    const col = { name: "x", type: "text" };
    expect(cellReadOnlyReason({ name: "id", type: "int4" }, c("1"), ["id"])).toMatch(/Primary key/);
    expect(cellReadOnlyReason(col, c("x", { t: true }), ["id"])).toMatch(/8 KB/);
    expect(cellReadOnlyReason(col, c("x", { b: true }), ["id"])).toMatch(/Binary/);
    expect(cellReadOnlyReason(col, c("x"), ["id"])).toBeNull();
  });
});

describe("filter and sort to request", () => {
  it("makeFilter covers value, in, null ops and incomplete input", () => {
    expect(makeFilter("a", "eq", "1")).toEqual({ column: "a", op: "eq", value: "1" });
    expect(makeFilter("a", "eq", "")).toBeNull();
    expect(makeFilter("a", "in", " x, y ,,z")).toEqual({
      column: "a",
      op: "in",
      values: ["x", "y", "z"],
    });
    expect(makeFilter("a", "in", " , ")).toBeNull();
    expect(makeFilter("a", "is_null", "ignored")).toEqual({ column: "a", op: "is_null" });
    expect(makeFilter("a", "bogus", "1")).toBeNull();
    expect(makeFilter("", "eq", "1")).toBeNull();
  });
  it("addFilter stops at 10", () => {
    let l = [] as ReturnType<typeof addFilter>;
    for (let i = 0; i < 12; i++) l = addFilter(l, { column: "a", op: "is_null" });
    expect(l).toHaveLength(10);
  });
  it("toggleSort cycles asc, desc, off; shift adds up to 3", () => {
    let s = toggleSort([], "a", false);
    expect(s).toEqual([{ column: "a", dir: "asc" }]);
    s = toggleSort(s, "a", false);
    expect(s).toEqual([{ column: "a", dir: "desc" }]);
    expect(toggleSort(s, "a", false)).toEqual([]);
    s = toggleSort(toggleSort(s, "b", true), "c", true);
    expect(s.map((x) => x.column)).toEqual(["a", "b", "c"]);
    expect(toggleSort(s, "d", true)).toHaveLength(3);
    expect(toggleSort(s, "b", false)).toEqual([{ column: "b", dir: "asc" }]);
    expect(flipSort(s, 1)[1]?.dir).toBe("desc");
  });
  it("builds exactly the pg.rows and pg.count bodies", () => {
    const t = { schema: "public", table: "posts" };
    const f = [{ column: "a", op: "eq", value: "1" }];
    expect(rowsRequest(t, f, [{ column: "a", dir: "desc" }], 2, 100)).toEqual({
      op: "pg.rows",
      schema: "public",
      table: "posts",
      filters: f,
      sort: [{ column: "a", dir: "desc" }],
      page: 2,
      pageSize: 100,
    });
    expect(countRequest(t, f)).toEqual({
      op: "pg.count",
      schema: "public",
      table: "posts",
      filters: f,
    });
  });
  it("prunes filters on columns that no longer exist", () => {
    expect(pruneToColumns([{ column: "a" }, { column: "z" }], ["a"])).toEqual([{ column: "a" }]);
  });
});

describe("console SQL", () => {
  it("quotes identifiers and writes E'' literals", () => {
    expect(quoteIdent('we"ird')).toBe('"we""ird"');
    expect(sqlString("it's \\ ok")).toBe("E'it''s \\\\ ok'");
  });
  it("writes the whole query", () => {
    const sql = buildSelectSql({
      schema: "public",
      table: "posts",
      filters: [
        { column: "status", op: "eq", value: "pub" },
        { column: "title", op: "contains", value: "50%_" },
        { column: "id", op: "in", values: ["1", "2"] },
        { column: "x", op: "not_null" },
      ],
      sort: [{ column: "views", dir: "desc" }],
      columns: ["id", "title"],
      limit: 50,
    });
    expect(sql).toBe(
      [
        'SELECT "id", "title"',
        'FROM "public"."posts"',
        "WHERE \"status\" = E'pub'",
        "  AND \"title\"::text ILIKE E'%50\\\\%\\\\_%'",
        "  AND \"id\" IN (E'1', E'2')",
        '  AND "x" IS NOT NULL',
        'ORDER BY "views" DESC NULLS LAST',
        "LIMIT 50;",
      ].join("\n"),
    );
    expect(
      buildSelectSql({ schema: "s", table: "t", filters: [], sort: [], columns: null, limit: 5 }),
    ).toBe('SELECT *\nFROM "s"."t"\nLIMIT 5;');
  });
  it("hands the SQL over once through the given store, never a URL", () => {
    const m = new Map<string, string>();
    const store = {
      getItem: (k: string) => m.get(k) ?? null,
      setItem: (k: string, v: string) => void m.set(k, v),
      removeItem: (k: string) => void m.delete(k),
    };
    putConsoleSql("SELECT 1;", store);
    expect(takeConsoleSql(store)).toBe("SELECT 1;");
    expect(takeConsoleSql(store)).toBeNull();
  });
});

describe("saved views and column prefs", () => {
  const mem = (init: Record<string, string> = {}) => {
    const m = new Map(Object.entries(init));
    return {
      getItem: (k: string) => m.get(k) ?? null,
      setItem: (k: string, v: string) => void m.set(k, v),
      removeItem: (k: string) => void m.delete(k),
    };
  };
  const good: SavedView = {
    name: "Mine",
    filters: [{ column: "a", op: "eq", value: "1" }],
    sort: [],
    hidden: ["b"],
  };
  const k = viewsKey("p/d", "public", "posts");

  it("round-trips", () => {
    const s = mem();
    expect(saveViews(s, k, [good])).toBe(true);
    expect(loadViews(s, k)).toEqual([good]);
  });
  it("ignores bad JSON, wrong shapes and bad entries", () => {
    expect(loadViews(mem({ [k]: "{not json" }), k)).toEqual([]);
    expect(loadViews(mem({ [k]: '{"a":1}' }), k)).toEqual([]);
    expect(
      loadViews(
        mem({
          [k]: JSON.stringify([
            good,
            { name: "", filters: [] },
            { ...good, filters: [{ column: "a", op: "DROP" }] },
          ]),
        }),
        k,
      ),
    ).toEqual([good]);
    expect(parseViews([good, good])).toHaveLength(1);
    const p = prefsKey("p/d", "public", "posts");
    expect(loadPrefs(mem({ [p]: "nope" }), p)).toEqual({ hidden: [], order: [] });
    expect(loadPrefs(mem({ [p]: '{"hidden":[1]}' }), p)).toEqual({ hidden: [], order: [] });
  });
  it("upsertView replaces by name", () => {
    expect(upsertView([good], { ...good, hidden: [] })[0]?.hidden).toEqual([]);
    expect(upsertView([good], { ...good, name: "Two" })).toHaveLength(2);
  });
  it("visibleColumns orders, hides, and never hides everything", () => {
    const all = [{ name: "a" }, { name: "b" }, { name: "c" }];
    expect(visibleColumns(all, { hidden: ["a"], order: ["c"] }).map((x) => x.name)).toEqual([
      "c",
      "b",
    ]);
    expect(visibleColumns(all, { hidden: ["a", "b", "c"], order: [] })).toHaveLength(3);
    expect(visibleColumns(all, { hidden: [], order: ["zzz"] })).toHaveLength(3);
    expect(moveColumn([], ["a", "b", "c"], "c", -1)).toEqual(["a", "c", "b"]);
  });
});
