import { readFileSync } from "node:fs";
import { join } from "node:path";
import type { DbCell, DbResultBody } from "@shared/contracts";
import { createElement } from "react";
import { renderToStaticMarkup } from "react-dom/server";
import { describe, expect, it } from "vitest";
import { CellEditor, editorKind } from "../src/web/components/CellEditor";
import { GridSheet, NO_MARK, type RowMark } from "../src/web/components/GridSheet";
import { PendingBar, ReviewBody } from "../src/web/components/PendingEdits";
import {
  addInsert,
  changeCount,
  describeFailure,
  editCell,
  editNewCell,
  emptyPending,
  guardText,
  keyOf,
  overCap,
  removeInsert,
  rowCount,
  summary,
  toEdits,
  toggleDelete,
} from "../src/web/lib/editModel";
import { tableEditability } from "../src/web/lib/gridModel";

const web = join(__dirname, "../src/web");
const src = (f: string) => readFileSync(join(web, f), "utf8");
const row1 = { rk: "1", key: { id: "1" } };

describe("pending edits (pure model)", () => {
  it("keeps an edit keyed by the primary key and drops it when the value goes back", () => {
    let p = editCell(emptyPending(), row1, "name", "ann", "anna");
    expect(changeCount(p)).toBe(1);
    p = editCell(p, row1, "name", "ann", "ann");
    expect(changeCount(p)).toBe(0);
    expect(p.updates).toEqual([]);
  });
  it("counts cells, new rows and deleted rows as changes, and rows for the cap", () => {
    let p = editCell(emptyPending(), row1, "name", "a", "b");
    p = editCell(p, row1, "doc", null, "{}");
    p = addInsert(p);
    p = toggleDelete(p, { rk: "9", key: { id: "9" } });
    expect(changeCount(p)).toBe(4);
    expect(rowCount(p)).toBe(3);
    expect(overCap(p)).toBe(false);
  });
  it("flags more than 50 rows", () => {
    let p = emptyPending();
    for (let i = 0; i < 51; i++)
      p = editCell(p, { rk: String(i), key: { id: String(i) } }, "n", "a", "b");
    expect(overCap(p)).toBe(true);
  });
  it("deleting a row drops its pending cell edits; deleting twice undoes it", () => {
    let p = editCell(emptyPending(), row1, "name", "a", "b");
    p = toggleDelete(p, row1);
    expect(p.updates).toEqual([]);
    expect(p.deletes).toHaveLength(1);
    p = toggleDelete(p, row1);
    expect(p.deletes).toEqual([]);
  });
  it("new rows get ids, take values and can be removed", () => {
    let p = addInsert(emptyPending(), { name: "copy" });
    p = addInsert(p);
    p = editNewCell(p, 2, "name", null);
    expect(p.inserts.map((i) => i.id)).toEqual([1, 2]);
    expect(p.inserts[1]?.values).toEqual({ name: null });
    p = removeInsert(p, 1);
    expect(p.inserts.map((i) => i.id)).toEqual([2]);
  });
  it("builds edits in the order updates, inserts, deletes, with labels", () => {
    let p = toggleDelete(emptyPending(), { rk: "3", key: { id: "3" } });
    p = addInsert(p, { name: "n" });
    p = editCell(p, row1, "name", "a", "b");
    const { edits, labels } = toEdits(p);
    expect(edits.map((e) => e.kind)).toEqual(["update", "insert", "delete"]);
    expect(labels[0]?.text).toContain("id = 1");
    expect(labels[1]?.text).toBe("new row 1");
  });
  it("guards a boolean as true or false, since the wire says t or f", () => {
    expect(guardText("bool", "t")).toBe("true");
    expect(guardText("bool", "f")).toBe("false");
    expect(guardText("bool", null)).toBeNull();
    expect(guardText("text", "t")).toBe("t");
    const p = editCell(emptyPending(), row1, "active", "t", "f");
    const e = toEdits(p, (c) => (c === "active" ? "bool" : "text")).edits[0];
    expect(e?.kind === "update" && e.changes[0]?.old).toBe("true");
  });
  it("finds the key of a loaded row, or null when a key cell is NULL", () => {
    const cols = [{ name: "id" }, { name: "n" }];
    expect(keyOf([{ v: "5" }, { v: "x" }], cols, ["id"])).toEqual({ id: "5" });
    expect(keyOf([{}, { v: "x" }], cols, ["id"])).toBeNull();
    expect(keyOf([{ v: "5" }], cols, ["missing"])).toBeNull();
  });
  it("summarises the changes", () => {
    let p = editCell(emptyPending(), row1, "name", "a", "b");
    p = addInsert(p);
    p = toggleDelete(p, { rk: "2", key: { id: "2" } });
    expect(summary(p)).toBe("1 cell in 1 row, 1 new row, 1 row deleted");
  });
});

describe("what a failed Apply says", () => {
  const labels = [
    { kind: "update" as const, text: "the row where id = 1" },
    { kind: "insert" as const, text: "new row 1" },
  ];
  const body = (error: DbResultBody["error"], at?: number): DbResultBody => ({
    ms: 1,
    error,
    failed_statement: at,
    applied: "none",
  });
  it("is null for a clean answer", () => {
    expect(describeFailure({ ms: 1 }, labels)).toBeNull();
  });
  it("names the row and says nothing was applied for a changed row", () => {
    const f = describeFailure(
      body({ sqlstate: "", message: "x", reason: "row_changed" }, 0),
      labels,
    );
    expect(f?.statement).toBe(0);
    expect(f?.message).toContain("Failed at the row where id = 1");
    expect(f?.message).toMatch(/changed or was removed since you loaded it/);
    expect(f?.message).toContain("Nothing was applied");
  });
  it("explains a duplicate key and keeps the Postgres code", () => {
    const f = describeFailure(
      body({ sqlstate: "23505", message: "dup", reason: "duplicate_key" }, 1),
      labels,
    );
    expect(f?.message).toContain("new row 1");
    expect(f?.message).toContain("duplicate a key");
    expect(f?.message).toContain("23505");
  });
  it("falls back to the database's own message", () => {
    const f = describeFailure(
      body(
        { sqlstate: "22P02", message: "invalid input syntax for type integer", reason: "other" },
        0,
      ),
      labels,
    );
    expect(f?.message).toContain("invalid input syntax");
  });
});

describe("which tables can be edited", () => {
  const cols = [{ name: "id" }, { name: "n" }];
  it("needs a table with a primary key whose columns are loaded", () => {
    expect(tableEditability({ kind: "table", primary_key: ["id"] }, cols).editable).toBe(true);
    expect(tableEditability({ kind: "partitioned", primary_key: ["id"] }, cols).editable).toBe(
      true,
    );
    expect(tableEditability({ kind: "table", primary_key: [] }, cols).reason).toMatch(
      /no primary key/,
    );
    expect(tableEditability({ kind: "view", primary_key: ["id"] }, cols).editable).toBe(false);
    expect(tableEditability({ kind: "table", primary_key: ["gone"] }, cols).editable).toBe(false);
  });
});

describe("the editor", () => {
  it("picks a control by type", () => {
    expect(editorKind("bool", "t")).toBe("bool");
    expect(editorKind("jsonb", "{}")).toBe("textarea");
    expect(editorKind("text", "x".repeat(100))).toBe("textarea");
    expect(editorKind("text", "a\nb")).toBe("textarea");
    expect(editorKind("int4", "1")).toBe("text");
  });
  it("renders a labelled input with a NULL button, and a select for a boolean", () => {
    const html = renderToStaticMarkup(
      createElement(CellEditor, {
        type: "text",
        column: "name",
        rowLabel: "row 3",
        initial: "a",
        onDone: () => {},
      }),
    );
    expect(html).toContain('aria-label="Edit name, row 3"');
    expect(html).toContain("Set name to NULL");
    const b = renderToStaticMarkup(
      createElement(CellEditor, {
        type: "bool",
        column: "active",
        rowLabel: "row 1",
        initial: "t",
        onDone: () => {},
      }),
    );
    expect(b).toContain("<select");
    expect(b).toContain("true");
  });
});

const cols = [
  { name: "id", type: "int4" },
  { name: "title", type: "text" },
];
const cell = (v?: string): DbCell => (v === undefined ? {} : { v });
const rows = [
  [cell("1"), cell("kept")],
  [cell("2"), cell("changed")],
  [cell("3"), cell("gone")],
  [cell(), cell()],
];
const editing = (marks: RowMark[], leading = 1) => ({
  marks,
  leading,
  rowKeys: ["+1", "2", "3", "4"],
  onCommit: () => {},
});
const render = (marks: RowMark[]) =>
  renderToStaticMarkup(
    createElement(GridSheet, {
      label: "Rows of public.posts",
      columns: cols,
      rows,
      keyColumns: ["id"],
      editing: editing(marks),
      pendingBar: createElement(PendingBar, {
        changes: 3,
        rows: 3,
        busy: false,
        onDiscard: () => {},
        onReview: () => {},
      }),
    }),
  );

describe("pending marks in the grid", () => {
  const html = render([
    { kind: "new", edited: [] },
    { edited: [1] },
    { kind: "deleted", edited: [] },
    { edited: [], failed: true },
  ]);
  it("is not a read-only grid any more", () => {
    const table = /<table[^>]*>/.exec(html)?.[0] ?? "";
    expect(table).not.toContain("aria-readonly");
    // and a read-only grid says so
    const ro = renderToStaticMarkup(createElement(GridSheet, { label: "x", columns: cols, rows }));
    expect(/<table[^>]*>/.exec(ro)?.[0]).toContain('aria-readonly="true"');
  });
  it("marks an edited cell with a class and text, not colour alone", () => {
    expect(html).toContain('class="ed"');
    expect(html).toContain("(pending change)");
  });
  it("marks a new row, a deleted row and a failed row, each with text for a screen reader", () => {
    expect(html).toContain('class="nw"');
    expect(html).toContain("(new row)");
    expect(html).toContain('class="del"');
    expect(html).toContain("(marked for deletion)");
    expect(html).toContain('class="bad"');
    expect(html).toContain("(this row&#x27;s change failed)");
  });
  it("shows + in the gutter of a new row and numbers the loaded rows from 1", () => {
    expect(html).toContain(">+</td>");
    expect(html).toContain(">1</td>");
  });
  it("leaves unmarked rows alone", () => {
    const plain = render([NO_MARK, NO_MARK, NO_MARK, NO_MARK]);
    expect(plain).not.toContain("pending change");
    expect(plain).not.toContain('class="del"');
  });
  it("puts the pending bar under the grid with Discard and Review & apply", () => {
    expect(html).toContain("3 changes");
    expect(html).toContain("Discard");
    expect(html).toContain("Review &amp; apply");
  });
  it("makes primary-key cells read-only except in a new row", () => {
    expect(html).toContain('aria-readonly="true"');
    expect(html).toContain("Primary key cells are read-only.");
  });
});

describe("PendingBar and the review dialog", () => {
  const bar = (over: Partial<Parameters<typeof PendingBar>[0]> = {}) =>
    renderToStaticMarkup(
      createElement(PendingBar, {
        changes: 1,
        rows: 1,
        busy: false,
        onDiscard: () => {},
        onReview: () => {},
        ...over,
      }),
    );
  it("is not drawn without changes and says 1 change in the singular", () => {
    expect(bar({ changes: 0, rows: 0 })).toBe("");
    expect(bar()).toContain("1 change<");
  });
  it("blocks Review over 50 rows and says why", () => {
    const html = bar({ changes: 51, rows: 51 });
    expect(html).toContain("up to 50 rows at a time");
    expect(html).toMatch(/disabled=""[^>]*>Review/);
  });
  it("lists the exact statements and the failure, as text", () => {
    const html = renderToStaticMarkup(
      createElement(ReviewBody, {
        summary: "1 cell in 1 row",
        statements: [`UPDATE "public"."t" SET "a" = '<b>x</b>' WHERE "id" = '1';`],
        failure: "Failed at the row where id = 1: nothing was applied.",
      }),
    );
    expect(html).toContain("&lt;b&gt;x&lt;/b&gt;");
    expect(html).not.toContain("<b>x</b>");
    expect(html).toContain("one transaction");
    expect(html).toContain("Failed at the row where id = 1");
    expect(html).toContain("1 cell in 1 row");
  });
});

describe("editing static rules", () => {
  const FILES = [
    "components/GridSheet.tsx",
    "components/CellEditor.tsx",
    "components/PendingEdits.tsx",
    "lib/editModel.ts",
    "routes/DatabaseTables.tsx",
  ];
  it("renders no HTML from data, no inline style attribute, no secrets in storage or the URL", () => {
    for (const f of FILES) {
      expect(src(f), f).not.toMatch(/dangerouslySetInnerHTML|innerHTML/);
      expect(src(f), f).not.toMatch(/\bstyle\s*=/);
      expect(src(f), f).not.toMatch(/localStorage\.setItem\([^)]*pending/i);
    }
  });
  it("never builds SQL in the browser: the page sends structured edits", () => {
    const page = src("routes/DatabaseTables.tsx");
    expect(page).toContain('op: "pg.batch"');
    expect(page).not.toMatch(/op: "pg\.exec"/);
  });
});
