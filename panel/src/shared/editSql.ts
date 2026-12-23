// The Tables grid's Apply: structured row edits in, parameterised statements out.
//
// Used twice, with the same code: the panel API builds the statements it sends to the agent
// (the browser never sends SQL), and the Review dialog shows the same statements with their
// parameters filled in. Nothing here touches the DOM or the network.
//
// Rules:
//  - identifiers are always double-quoted with " doubled, and schema-qualified;
//  - values are always parameters ($n, text format); NULL is a null parameter, never the
//    text "NULL";
//  - an UPDATE is guarded by the primary key and by the old value of every column it
//    changes, compared as text ("c"::text IS NOT DISTINCT FROM $n::text): plain
//    IS NOT DISTINCT FROM fails for json and point and misleads for box;
//  - a DELETE is guarded by the primary key only (on purpose: a delete after
//    someone else's edit goes ahead, behind the hold button);
//  - every statement must touch exactly one row; the agent rolls the whole batch back
//    when one does not.

export const MAX_BATCH_EDITS = 50;
export const MAX_VALUE_BYTES = 8 * 1024;
export const MAX_IDENT_BYTES = 63;

export type ColumnChange = { column: string; old: string | null; value: string | null };
export type RowEdit =
  | { kind: "update"; key: Record<string, string>; changes: ColumnChange[] }
  | { kind: "insert"; values: { column: string; value: string | null }[] }
  | { kind: "delete"; key: Record<string, string> };

export type TableMeta = {
  schema: string;
  table: string;
  primaryKey: string[];
  // The catalog's columns, when known (the web has them). The API passes null: it has no
  // catalog, and the agent checks the names against the real one inside the transaction.
  columns: string[] | null;
  kind?: string;
};

export type BatchStmt = { sql: string; params: (string | null)[]; expected_rows: number };
export type BatchCheck = {
  schema: string;
  table: string;
  primary_key: string[];
  write_columns: string[];
};

export class EditError extends Error {}

const enc = new TextEncoder();
const byteLen = (s: string) => enc.encode(s).length;

export function quoteIdent(name: string): string {
  if (name.length === 0) throw new EditError("An empty name can't be quoted.");
  if (name.includes("\u0000")) throw new EditError("A name can't hold a NUL character.");
  return `"${name.replaceAll('"', '""')}"`;
}

const qualified = (m: TableMeta) => `${quoteIdent(m.schema)}.${quoteIdent(m.table)}`;

// What the Review dialog shows in place of a parameter. Display only, never sent.
export function previewLiteral(v: string | null): string {
  return v === null ? "NULL" : `'${v.replaceAll("'", "''")}'`;
}

const EDITABLE_KINDS = new Set(["table", "partitioned"]);

const nameOk = (n: string) =>
  n.length > 0 && !n.includes("\u0000") && byteLen(n) <= MAX_IDENT_BYTES;

// The checks that need no database. Returns a message, or null when the edits are sound.
export function validateEdits(m: TableMeta, edits: RowEdit[]): string | null {
  if (edits.length === 0) return "There is nothing to apply.";
  if (edits.length > MAX_BATCH_EDITS) {
    return `Apply works on up to ${MAX_BATCH_EDITS} rows at a time; apply these, then the rest.`;
  }
  if (m.kind !== undefined && !EDITABLE_KINDS.has(m.kind)) {
    return `This is a ${m.kind}, so its rows are read-only.`;
  }
  if (m.primaryKey.length === 0) {
    return "This table has no primary key, so its rows are read-only.";
  }
  if (![m.schema, m.table, ...m.primaryKey].every(nameOk)) {
    return "A table or column name is not valid.";
  }
  const known = m.columns ? new Set(m.columns) : null;
  const pk = new Set(m.primaryKey);
  if (known) {
    for (const k of m.primaryKey) if (!known.has(k)) return `Unknown column "${k}".`;
  }
  const checkCol = (c: string): string | null => {
    if (!nameOk(c)) return "A column name is not valid.";
    if (known && !known.has(c)) return `Unknown column "${c}".`;
    return null;
  };
  const checkKey = (key: Record<string, string>): string | null => {
    const have = Object.keys(key);
    if (have.length !== pk.size || !have.every((k) => pk.has(k))) {
      return "A row's key must be exactly the primary key columns.";
    }
    for (const k of have) {
      const v = key[k];
      if (typeof v !== "string" || byteLen(v) > MAX_VALUE_BYTES) return "A key value is not valid.";
    }
    return null;
  };
  const checkValue = (v: string | null): string | null =>
    v !== null && byteLen(v) > MAX_VALUE_BYTES
      ? `A value is over ${MAX_VALUE_BYTES / 1024} KiB and can't be applied here.`
      : null;
  for (const e of edits) {
    if (e.kind === "update") {
      const bad = checkKey(e.key);
      if (bad) return bad;
      if (e.changes.length === 0) return "An update changes no column.";
      const seen = new Set<string>();
      for (const ch of e.changes) {
        const b = checkCol(ch.column) ?? checkValue(ch.value) ?? checkValue(ch.old);
        if (b) return b;
        if (pk.has(ch.column)) {
          return `"${ch.column}" is part of the primary key and can't be edited.`;
        }
        if (seen.has(ch.column)) return `Column "${ch.column}" is changed twice in one row.`;
        seen.add(ch.column);
      }
    } else if (e.kind === "delete") {
      const bad = checkKey(e.key);
      if (bad) return bad;
    } else {
      const seen = new Set<string>();
      for (const v of e.values) {
        const b = checkCol(v.column) ?? checkValue(v.value);
        if (b) return b;
        if (seen.has(v.column)) return `Column "${v.column}" is set twice in one row.`;
        seen.add(v.column);
      }
    }
  }
  return null;
}

// One statement per edit, in order, so statement i belongs to edits[i]. `bind` returns what goes
// into the SQL for a value: "$n" (collecting the value) or, for the preview, a literal.
function statements(
  m: TableMeta,
  edits: RowEdit[],
  mode: "params" | "preview",
): { sql: string; params: (string | null)[] }[] {
  const t = qualified(m);
  return edits.map((e) => {
    const params: (string | null)[] = [];
    const bind = (v: string | null): string => {
      if (mode === "preview") return previewLiteral(v);
      params.push(v);
      return `$${params.length}`;
    };
    const keyWhere = (key: Record<string, string>) =>
      m.primaryKey.map((k) => `${quoteIdent(k)} = ${bind(key[k] ?? null)}`);
    let sql: string;
    if (e.kind === "update") {
      const set = e.changes.map((c) => `${quoteIdent(c.column)} = ${bind(c.value)}`);
      const where = [
        ...keyWhere(e.key),
        ...e.changes.map(
          (c) => `${quoteIdent(c.column)}::text IS NOT DISTINCT FROM ${bind(c.old)}::text`,
        ),
      ];
      sql = `UPDATE ${t} SET ${set.join(", ")} WHERE ${where.join(" AND ")}`;
    } else if (e.kind === "delete") {
      sql = `DELETE FROM ${t} WHERE ${keyWhere(e.key).join(" AND ")}`;
    } else if (e.values.length === 0) {
      sql = `INSERT INTO ${t} DEFAULT VALUES`;
    } else {
      const cols = e.values.map((v) => quoteIdent(v.column)).join(", ");
      const vals = e.values.map((v) => bind(v.value)).join(", ");
      sql = `INSERT INTO ${t} (${cols}) VALUES (${vals})`;
    }
    return { sql, params };
  });
}

// The batch the agent receives. Throws EditError when the edits are not sound.
export function buildBatch(
  m: TableMeta,
  edits: RowEdit[],
): { batch: BatchStmt[]; check: BatchCheck } {
  const bad = validateEdits(m, edits);
  if (bad) throw new EditError(bad);
  const batch = statements(m, edits, "params").map((s) => ({
    sql: s.sql,
    params: s.params,
    expected_rows: 1,
  }));
  const cols = new Set<string>();
  for (const e of edits) {
    if (e.kind === "update") for (const c of e.changes) cols.add(c.column);
    else if (e.kind === "insert") for (const v of e.values) cols.add(v.column);
  }
  return {
    batch,
    check: {
      schema: m.schema,
      table: m.table,
      primary_key: [...m.primaryKey],
      write_columns: [...cols],
    },
  };
}

// The exact statements as text with the parameters filled in, for the Review dialog.
export function previewBatch(m: TableMeta, edits: RowEdit[]): string[] {
  const bad = validateEdits(m, edits);
  if (bad) throw new EditError(bad);
  return statements(m, edits, "preview").map((s) => `${s.sql};`);
}
