import type { DbFilter, DbSort } from "@shared/contracts";

// SQL text for "Open in console": the query the Tables page is showing, written out so it can
// be run or edited in the console. The Tables page itself never sends this text; it sends
// pg.rows with bound parameters. This is a read-only SELECT, and the console runs it as a
// read. Values are written as E'' string literals: an E'' string means the same thing whether
// standard_conforming_strings is on or off, so a backslash can never end the literal.

export const quoteIdent = (name: string) => `"${name.replaceAll('"', '""')}"`;

export const sqlString = (v: string) => `E'${v.replaceAll("\\", "\\\\").replaceAll("'", "''")}'`;

const likeEscape = (v: string) =>
  v.replaceAll("\\", "\\\\").replaceAll("%", "\\%").replaceAll("_", "\\_");

const CMP: Record<string, string> = {
  eq: "=",
  ne: "<>",
  lt: "<",
  le: "<=",
  gt: ">",
  ge: ">=",
};

export function filterSql(f: DbFilter): string | null {
  const col = quoteIdent(f.column);
  const v = f.value ?? "";
  switch (f.op) {
    case "eq":
    case "ne":
    case "lt":
    case "le":
    case "gt":
    case "ge":
      return f.value === undefined ? null : `${col} ${CMP[f.op]} ${sqlString(v)}`;
    case "contains":
      return f.value === undefined ? null : `${col}::text ILIKE ${sqlString(`%${likeEscape(v)}%`)}`;
    case "starts_with":
      return f.value === undefined ? null : `${col}::text ILIKE ${sqlString(`${likeEscape(v)}%`)}`;
    case "is_null":
      return `${col} IS NULL`;
    case "not_null":
      return `${col} IS NOT NULL`;
    case "in": {
      const vals = f.values ?? [];
      if (vals.length === 0) return null;
      return `${col} IN (${vals.map(sqlString).join(", ")})`;
    }
    default:
      return null;
  }
}

export function buildSelectSql(q: {
  schema: string;
  table: string;
  filters: DbFilter[];
  sort: DbSort[];
  // Visible columns, in order. Null means "all of them": SELECT *.
  columns: string[] | null;
  limit: number;
}): string {
  const list = q.columns && q.columns.length > 0 ? q.columns.map(quoteIdent).join(", ") : "*";
  const where = q.filters.map(filterSql).filter((x): x is string => x !== null);
  const order = q.sort.map(
    (s) => `${quoteIdent(s.column)} ${s.dir === "desc" ? "DESC" : "ASC"} NULLS LAST`,
  );
  const lines = [`SELECT ${list}`, `FROM ${quoteIdent(q.schema)}.${quoteIdent(q.table)}`];
  if (where.length > 0) lines.push(`WHERE ${where.join("\n  AND ")}`);
  if (order.length > 0) lines.push(`ORDER BY ${order.join(", ")}`);
  lines.push(`LIMIT ${q.limit};`);
  return lines.join("\n");
}

// ---- the hand-off to the console ------------------------------------------------------
// The SQL goes through sessionStorage, never the URL (a URL is logged and shared).

export const CONSOLE_HANDOFF_KEY = "modulo:console:handoff";

type Store = Pick<Storage, "getItem" | "setItem" | "removeItem">;

export function putConsoleSql(sql: string, store: Store = sessionStorage): void {
  try {
    store.setItem(CONSOLE_HANDOFF_KEY, sql);
  } catch {
    // Storage full or blocked: the console just opens empty.
  }
}

// Reads the SQL once and removes it.
export function takeConsoleSql(store: Store = sessionStorage): string | null {
  try {
    const sql = store.getItem(CONSOLE_HANDOFF_KEY);
    store.removeItem(CONSOLE_HANDOFF_KEY);
    return sql;
  } catch {
    return null;
  }
}
