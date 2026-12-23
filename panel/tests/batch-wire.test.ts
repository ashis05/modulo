// The wire between the grid and the agent. Each scenario is what the web's Apply sends (op
// pg.batch), run through the API's zod schema and its pg.batch -> pg.exec mapping. The JSON
// that comes out is pinned in contracts/testdata/batch_wire.json, and the agent's Go test
// (agent/internal/dbq/batch_wire_test.go) reads the same file: strict decode (unknown
// fields refused, as the helper does) and BatchProblem. A change on one side that the other
// does not follow fails a test here or there.
//
// To regenerate after an intended change: UPDATE_WIRE=1 pnpm --dir panel vitest run tests/batch-wire.test.ts

import { readFileSync, writeFileSync } from "node:fs";
import { fileURLToPath } from "node:url";
import { describe, expect, it } from "vitest";
import { toInput, writeInput } from "../src/server/routes/db-browser";
import type { RowEdit } from "../src/shared/editSql";

const FILE = fileURLToPath(new URL("../../contracts/testdata/batch_wire.json", import.meta.url));
const KEY = "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=";

type Scenario = { name: string; schema: string; table: string; pk: string[]; edits: RowEdit[] };
const upd = (
  key: Record<string, string>,
  column: string,
  old: string | null,
  value: string | null,
): RowEdit => ({
  kind: "update",
  key,
  changes: [{ column, old, value }],
});

const scenarios: Scenario[] = [
  {
    name: "text cell, integer pk",
    schema: "public",
    table: "users",
    pk: ["id"],
    edits: [upd({ id: "1" }, "name", "old", "new")],
  },
  {
    name: "text cell, uuid pk",
    schema: "public",
    table: "users",
    pk: ["id"],
    edits: [upd({ id: "0b6f4a52-39a2-4a3e-9c3a-5d7c2f0f9d11" }, "name", "a", "b")],
  },
  {
    name: "bool cell",
    schema: "public",
    table: "users",
    pk: ["id"],
    edits: [upd({ id: "2" }, "active", "true", "false")],
  },
  {
    name: "set to NULL",
    schema: "public",
    table: "users",
    pk: ["id"],
    edits: [upd({ id: "3" }, "note", "hello", null)],
  },
  {
    name: "from NULL",
    schema: "public",
    table: "users",
    pk: ["id"],
    edits: [upd({ id: "3" }, "note", null, "hello")],
  },
  {
    name: "number cell",
    schema: "public",
    table: "orders",
    pk: ["id"],
    edits: [upd({ id: "9" }, "total", "10.50", "12.25")],
  },
  {
    name: "timestamp cell",
    schema: "public",
    table: "orders",
    pk: ["id"],
    edits: [upd({ id: "9" }, "placed_at", "2026-12-01 10:00:00+00", "2026-12-02 11:30:00+00")],
  },
  {
    name: "json cell",
    schema: "public",
    table: "orders",
    pk: ["id"],
    edits: [upd({ id: "9" }, "meta", '{"a": 1}', '{"a":2,"b":[1,2]}')],
  },
  {
    name: "non-public schema and odd names",
    schema: "billing",
    table: "Line Items",
    pk: ["item id"],
    edits: [upd({ "item id": "4" }, 'we"ird', "x", "y")],
  },
  {
    name: "composite pk",
    schema: "public",
    table: "member",
    pk: ["org", "user"],
    edits: [upd({ org: "1", user: "2" }, "role", "dev", "admin")],
  },
  {
    name: "insert",
    schema: "public",
    table: "users",
    pk: ["id"],
    edits: [
      {
        kind: "insert",
        values: [
          { column: "name", value: "Ann" },
          { column: "note", value: null },
        ],
      },
    ],
  },
  {
    name: "insert with defaults only",
    schema: "public",
    table: "users",
    pk: ["id"],
    edits: [{ kind: "insert", values: [] }],
  },
  {
    name: "delete",
    schema: "public",
    table: "users",
    pk: ["id"],
    edits: [{ kind: "delete", key: { id: "7" } }],
  },
  {
    name: "mixed batch",
    schema: "public",
    table: "users",
    pk: ["id"],
    edits: [
      upd({ id: "1" }, "name", "a", "b"),
      { kind: "insert", values: [{ column: "name", value: "C" }] },
      { kind: "delete", key: { id: "7" } },
    ],
  },
];

// What the web's Apply posts (DatabaseTables.tsx), as it arrives over JSON.
const body = (s: Scenario) =>
  JSON.parse(
    JSON.stringify({
      op: "pg.batch",
      schema: s.schema,
      table: s.table,
      primaryKey: s.pk,
      edits: s.edits,
      confirm: "simple",
    }),
  );

describe("the grid's Apply on the wire", () => {
  const wire = scenarios.map((s) => {
    const parsed = writeInput.safeParse(body(s));
    if (!parsed.success) throw new Error(`${s.name}: ${JSON.stringify(parsed.error.issues)}`);
    return { name: s.name, input: toInput(parsed.data, KEY) };
  });

  it("every scenario passes the API's schema and keeps the agent's contract shape", () => {
    for (const w of wire) {
      expect(Object.keys(w.input).sort(), w.name).toEqual([
        "batch",
        "check",
        "confirm",
        "op",
        "result_key",
      ]);
      expect(w.input.op).toBe("pg.exec");
      expect((w.input as { sql?: string }).sql).toBeUndefined();
      for (const st of w.input.batch ?? []) {
        expect(Object.keys(st).sort(), w.name).toEqual(["expected_rows", "params", "sql"]);
        expect(st.sql).not.toMatch(/\bNULL\b.*\$|'/); // values are parameters, never in the text
      }
    }
  });

  it("matches the golden file the agent's Go test reads", () => {
    const text = `${JSON.stringify(wire, null, 2)}\n`;
    if (process.env.UPDATE_WIRE) writeFileSync(FILE, text);
    expect(readFileSync(FILE, "utf8")).toBe(text);
  });
});
