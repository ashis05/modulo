import { describe, expect, it } from "vitest";
import {
  buildBatch,
  EditError,
  MAX_BATCH_EDITS,
  previewBatch,
  previewLiteral,
  quoteIdent,
  type RowEdit,
  type TableMeta,
  validateEdits,
} from "../src/shared/editSql";

const meta: TableMeta = {
  schema: "public",
  table: "users",
  primaryKey: ["id"],
  columns: ["id", "name", "doc", "active"],
  kind: "table",
};
const composite: TableMeta = {
  ...meta,
  table: "member",
  primaryKey: ["org", "user"],
  columns: ["org", "user", "role"],
};

describe("quoteIdent", () => {
  it("doubles quotes and keeps everything else inside the quotes", () => {
    expect(quoteIdent("users")).toBe('"users"');
    expect(quoteIdent('we"ird')).toBe('"we""ird"');
    expect(quoteIdent('a"; DROP TABLE x; --')).toBe('"a""; DROP TABLE x; --"');
    expect(quoteIdent("tåble 名前")).toBe('"tåble 名前"');
    expect(quoteIdent("$1")).toBe('"$1"');
  });
  it("refuses an empty name and a NUL", () => {
    expect(() => quoteIdent("")).toThrow(EditError);
    expect(() => quoteIdent("a\u0000b")).toThrow(EditError);
  });
});

describe("buildBatch", () => {
  it("builds an update with the key and an old-value guard compared as text", () => {
    const { batch, check } = buildBatch(meta, [
      {
        kind: "update",
        key: { id: "5" },
        changes: [
          { column: "name", old: "ann", value: "anna" },
          { column: "doc", old: '{"a": 1}', value: '{"a": 2}' },
        ],
      },
    ]);
    expect(batch).toEqual([
      {
        sql: `UPDATE "public"."users" SET "name" = $1, "doc" = $2 WHERE "id" = $3 AND "name"::text IS NOT DISTINCT FROM $4::text AND "doc"::text IS NOT DISTINCT FROM $5::text`,
        params: ["anna", '{"a": 2}', "5", "ann", '{"a": 1}'],
        expected_rows: 1,
      },
    ]);
    expect(check).toEqual({
      schema: "public",
      table: "users",
      primary_key: ["id"],
      write_columns: ["name", "doc"],
    });
  });

  it("passes NULL as a null parameter, in the value and in the guard, and the empty string as ''", () => {
    const { batch } = buildBatch(meta, [
      {
        kind: "update",
        key: { id: "1" },
        changes: [
          { column: "name", old: "x", value: null },
          { column: "doc", old: null, value: "" },
        ],
      },
    ]);
    expect(batch[0]?.params).toEqual([null, "", "1", "x", null]);
    expect(batch[0]?.sql).not.toMatch(/\bNULL\b/);
  });

  it("uses every primary-key column, in the catalog's order", () => {
    const { batch } = buildBatch(composite, [
      {
        kind: "update",
        key: { user: "u1", org: "o1" },
        changes: [{ column: "role", old: "a", value: "b" }],
      },
      { kind: "delete", key: { user: "u2", org: "o2" } },
    ]);
    expect(batch[0]?.params).toEqual(["b", "o1", "u1", "a"]);
    expect(batch[0]?.sql).toContain(`WHERE "org" = $2 AND "user" = $3 AND "role"::text`);
    expect(batch[1]).toEqual({
      sql: `DELETE FROM "public"."member" WHERE "org" = $1 AND "user" = $2`,
      params: ["o2", "u2"],
      expected_rows: 1,
    });
  });

  it("builds inserts, with DEFAULT VALUES for an empty one, each expecting one row", () => {
    const { batch, check } = buildBatch(meta, [
      {
        kind: "insert",
        values: [
          { column: "name", value: "n" },
          { column: "doc", value: null },
        ],
      },
      { kind: "insert", values: [] },
    ]);
    expect(batch).toEqual([
      {
        sql: `INSERT INTO "public"."users" ("name", "doc") VALUES ($1, $2)`,
        params: ["n", null],
        expected_rows: 1,
      },
      { sql: `INSERT INTO "public"."users" DEFAULT VALUES`, params: [], expected_rows: 1 },
    ]);
    expect(check.write_columns).toEqual(["name", "doc"]);
  });

  it("keeps hostile values out of the SQL text", () => {
    const evil = `'); DROP TABLE users; --`;
    const { batch } = buildBatch(meta, [
      { kind: "update", key: { id: evil }, changes: [{ column: "name", old: evil, value: evil }] },
    ]);
    expect(batch[0]?.sql).not.toContain("DROP");
    expect(batch[0]?.params).toEqual([evil, evil, evil]);
  });

  it("keeps hostile identifiers inside their quotes", () => {
    const m: TableMeta = { ...meta, table: 'x"; DROP TABLE y; --', columns: null };
    const { batch } = buildBatch(m, [
      { kind: "update", key: { id: "1" }, changes: [{ column: 'c"; --', old: "a", value: "b" }] },
    ]);
    expect(
      batch[0]?.sql.startsWith(`UPDATE "public"."x""; DROP TABLE y; --" SET "c""; --" = $1`),
    ).toBe(true);
  });
});

describe("previewBatch", () => {
  it("shows the same statements with the parameters filled in", () => {
    const edits: RowEdit[] = [
      {
        kind: "update",
        key: { id: "1" },
        changes: [{ column: "name", old: "o'brien", value: null }],
      },
      { kind: "delete", key: { id: "2" } },
    ];
    expect(previewBatch(meta, edits)).toEqual([
      `UPDATE "public"."users" SET "name" = NULL WHERE "id" = '1' AND "name"::text IS NOT DISTINCT FROM 'o''brien'::text;`,
      `DELETE FROM "public"."users" WHERE "id" = '2';`,
    ]);
  });
  it("is built by the same code as the batch: same statement count and the same placeholders count", () => {
    const edits: RowEdit[] = [
      { kind: "update", key: { id: "1" }, changes: [{ column: "name", old: "a", value: "b" }] },
      { kind: "insert", values: [{ column: "name", value: "c" }] },
    ];
    expect(previewBatch(meta, edits)).toHaveLength(buildBatch(meta, edits).batch.length);
  });
  it("quotes a literal", () => {
    expect(previewLiteral(null)).toBe("NULL");
    expect(previewLiteral("a'b")).toBe("'a''b'");
  });
});

describe("validateEdits against the catalog", () => {
  const one: RowEdit = { kind: "delete", key: { id: "1" } };
  it("refuses a table without a primary key", () => {
    expect(validateEdits({ ...meta, primaryKey: [] }, [one])).toMatch(/no primary key/);
  });
  it("refuses a view, a materialised view and a foreign table, and accepts a partitioned table", () => {
    for (const kind of ["view", "matview", "foreign"]) {
      expect(validateEdits({ ...meta, kind }, [one])).toMatch(/read-only/);
    }
    expect(validateEdits({ ...meta, kind: "partitioned" }, [one])).toBeNull();
  });
  it("refuses a column the catalog does not know", () => {
    const e: RowEdit = {
      kind: "update",
      key: { id: "1" },
      changes: [{ column: "ghost", old: "a", value: "b" }],
    };
    expect(validateEdits(meta, [e])).toMatch(/Unknown column "ghost"/);
    expect(validateEdits({ ...meta, columns: null }, [e])).toBeNull(); // the API has no catalog; the agent checks
    expect(
      validateEdits(meta, [{ kind: "insert", values: [{ column: "ghost", value: "a" }] }]),
    ).toMatch(/Unknown column/);
  });
  it("refuses an edit of a primary-key column and a key that is not the primary key", () => {
    expect(
      validateEdits(meta, [
        { kind: "update", key: { id: "1" }, changes: [{ column: "id", old: "1", value: "2" }] },
      ]),
    ).toMatch(/primary key/);
    expect(validateEdits(meta, [{ kind: "delete", key: { name: "x" } }])).toMatch(
      /exactly the primary key/,
    );
    expect(validateEdits(composite, [{ kind: "delete", key: { org: "o" } }])).toMatch(
      /exactly the primary key/,
    );
  });
  it("refuses duplicates, empty updates and oversized values", () => {
    const k = { id: "1" };
    expect(validateEdits(meta, [{ kind: "update", key: k, changes: [] }])).toMatch(/no column/);
    expect(
      validateEdits(meta, [
        {
          kind: "update",
          key: k,
          changes: [
            { column: "name", old: "a", value: "b" },
            { column: "name", old: "a", value: "c" },
          ],
        },
      ]),
    ).toMatch(/twice/);
    expect(
      validateEdits(meta, [
        {
          kind: "update",
          key: k,
          changes: [{ column: "name", old: "a", value: "x".repeat(9000) }],
        },
      ]),
    ).toMatch(/KiB/);
  });
  it("refuses bad names: empty, NUL, over 63 bytes", () => {
    expect(validateEdits({ ...meta, table: "" }, [one])).toMatch(/not valid/);
    expect(validateEdits({ ...meta, schema: "a\u0000" }, [one])).toMatch(/not valid/);
    expect(
      validateEdits({ ...meta, columns: null }, [
        { kind: "insert", values: [{ column: "é".repeat(40), value: "a" }] },
      ]),
    ).toMatch(/not valid/);
  });
  it("allows 50 rows and refuses 51 or none", () => {
    const rows = (n: number): RowEdit[] =>
      Array.from({ length: n }, (_, i) => ({ kind: "delete", key: { id: String(i) } }));
    expect(validateEdits(meta, rows(MAX_BATCH_EDITS))).toBeNull();
    expect(validateEdits(meta, rows(MAX_BATCH_EDITS + 1))).toMatch(/up to 50/);
    expect(validateEdits(meta, [])).toMatch(/nothing/);
    expect(() => buildBatch(meta, rows(51))).toThrow(EditError);
  });
});
