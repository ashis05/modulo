import { classify, refusal, splitSql, stripSql } from "@shared/sql";

// Everything the SQL console decides before it sends anything, as pure
// functions so the tests can exercise it: which text runs (the selection or
// everything), whether it is a built-in lookup, and which confirmation it needs.
// The agent re-checks all of it; this only chooses what to ask.

// The text a Run press runs: the selected part when something other than white
// space is selected, else the whole editor. The caller captures it ONCE, when
// Run is pressed, and uses that same string for the dialog and the request.
export function captureRun(value: string, start: number, end: number): string {
  const a = Math.max(0, Math.min(start, end));
  const b = Math.min(value.length, Math.max(start, end));
  const picked = value.slice(a, b);
  return picked.trim() === "" ? value : picked;
}

// ---- built-in lookups (not psql) ----------------------------------------------

export const META_HELP: { cmd: string; text: string }[] = [
  { cmd: "\\dt", text: "list tables" },
  { cmd: "\\dv", text: "list views" },
  { cmd: "\\di", text: "list indexes" },
  { cmd: "\\dn", text: "list schemas" },
  { cmd: "\\df", text: "list functions" },
  { cmd: "\\d name", text: "show the columns of a table or view (also \\d schema.name)" },
  { cmd: "\\?", text: "show this list" },
];

const NOT_SYSTEM =
  "n.nspname NOT IN ('pg_catalog', 'information_schema') AND n.nspname !~ '^pg_toast'";

// Fixed catalog queries. A name from the user only ever travels as a parameter.
const LOOKUPS: Record<string, string> = {
  dt: `SELECT n.nspname AS schema, c.relname AS name, pg_get_userbyid(c.relowner) AS owner FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace WHERE c.relkind IN ('r', 'p', 'f') AND ${NOT_SYSTEM} ORDER BY 1, 2`,
  dv: `SELECT n.nspname AS schema, c.relname AS name, pg_get_userbyid(c.relowner) AS owner FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace WHERE c.relkind IN ('v', 'm') AND ${NOT_SYSTEM} ORDER BY 1, 2`,
  di: `SELECT n.nspname AS schema, c.relname AS name, t.relname AS "table" FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace JOIN pg_index x ON x.indexrelid = c.oid JOIN pg_class t ON t.oid = x.indrelid WHERE c.relkind IN ('i', 'I') AND ${NOT_SYSTEM} ORDER BY 1, 3, 2`,
  dn: `SELECT n.nspname AS name, pg_get_userbyid(n.nspowner) AS owner FROM pg_namespace n WHERE n.nspname !~ '^pg_' AND n.nspname <> 'information_schema' ORDER BY 1`,
  df: `SELECT n.nspname AS schema, p.proname AS name, pg_get_function_arguments(p.oid) AS arguments, pg_get_function_result(p.oid) AS result FROM pg_proc p JOIN pg_namespace n ON n.oid = p.pronamespace WHERE ${NOT_SYSTEM} ORDER BY 1, 2`,
};

const DESCRIBE_COLUMNS = `SELECT a.attnum AS "#", a.attname AS name, pg_catalog.format_type(a.atttypid, a.atttypmod) AS type, CASE WHEN a.attnotnull THEN 'not null' ELSE '' END AS nullable, pg_get_expr(d.adbin, d.adrelid) AS "default" FROM pg_attribute a JOIN pg_class c ON c.oid = a.attrelid JOIN pg_namespace n ON n.oid = c.relnamespace LEFT JOIN pg_attrdef d ON d.adrelid = a.attrelid AND d.adnum = a.attnum WHERE a.attnum > 0 AND NOT a.attisdropped AND c.relkind IN ('r', 'v', 'm', 'p', 'f')`;

export type Meta =
  | { kind: "query"; sql: string; params: string[] }
  | { kind: "help" }
  | { kind: "note"; message: string };

const OTHER = "That backslash command isn't built in. Type \\? to see the ones that are.";

// One name part, folded to lower case unless quoted. null when it isn't a name.
function namePart(raw: string): string | null {
  if (/^"([^"]|"")+"$/.test(raw)) return raw.slice(1, -1).replace(/""/g, '"');
  if (/^[A-Za-z_][A-Za-z0-9_$]*$/.test(raw)) return raw.toLowerCase();
  return null;
}

function parseName(arg: string): string[] | null {
  const parts = arg.match(/"(?:[^"]|"")+"|[^.]+/g);
  if (!parts || parts.length > 2 || parts.join(".") !== arg) return null;
  const names = parts.map((p) => namePart(p.trim()));
  return names.every((n): n is string => n !== null) ? names : null;
}

// Null when the text is not a backslash command at all. Only the whole input
// counts: one line, one command.
export function parseMeta(text: string): Meta | null {
  const t = text.trim();
  if (!t.startsWith("\\")) return null;
  if (/[\r\n]/.test(t)) return { kind: "note", message: OTHER };
  const m = /^\\(\?|[a-zA-Z]+)\s*(.*?)\s*;?\s*$/.exec(t);
  if (!m) return { kind: "note", message: OTHER };
  const cmd = m[1] as string;
  const arg = m[2] as string;
  if (cmd === "?" && arg === "") return { kind: "help" };
  if (cmd in LOOKUPS && arg === "") {
    return { kind: "query", sql: LOOKUPS[cmd] as string, params: [] };
  }
  if (cmd === "d") {
    if (arg === "") {
      return {
        kind: "note",
        message: "Give a name: \\d name or \\d schema.name. \\dt lists the tables.",
      };
    }
    const names = parseName(arg);
    if (!names)
      return { kind: "note", message: "That isn't a table name. Use \\d name or \\d schema.name." };
    if (names.length === 1) {
      return {
        kind: "query",
        sql: `${DESCRIBE_COLUMNS} AND c.relname = $1 AND pg_table_is_visible(c.oid) ORDER BY a.attnum`,
        params: names,
      };
    }
    return {
      kind: "query",
      sql: `${DESCRIBE_COLUMNS} AND n.nspname = $1 AND c.relname = $2 ORDER BY a.attnum`,
      params: names,
    };
  }
  return { kind: "note", message: OTHER };
}

// ---- the plan for one press of Run ----------------------------------------------

// SELECT INTO creates a table, a WITH can hold a DELETE, EXPLAIN ANALYZE runs
// its statement: none of those are plain reads.
const READ_WORDS = new Set(["select", "with", "show", "explain", "values", "table"]);
const WRITE_TOKENS =
  /\b(insert|update|delete|merge|truncate|drop|alter|create|grant|revoke|copy|call|do|set|reset|lock|vacuum|reindex|cluster|comment|refresh|notify|listen)\b/;

export function looksWrite(statement: string): boolean {
  const text = stripSql(statement).toLowerCase().trim();
  const word = classify(statement).verb.toLowerCase();
  const readish =
    READ_WORDS.has(word) &&
    !WRITE_TOKENS.test(text) &&
    !/\binto\b/.test(text) &&
    !(word === "explain" && /\banalyze\b/.test(text));
  return !readish;
}

export type RunPlan =
  | { kind: "empty" }
  | { kind: "help" }
  | { kind: "note"; message: string }
  | { kind: "read"; sql: string; params: string[] }
  | {
      kind: "write";
      sql: string;
      count: number;
      needsName: boolean; // some statement needs the typed database name
      removes: boolean; // ...and something really takes data away
      keyword: string; // the first statement that needs the name, for the dialog
    };

export function planRun(text: string, writesOn: boolean): RunPlan {
  if (text.trim() === "") return { kind: "empty" };
  const meta = parseMeta(text);
  if (meta) {
    return meta.kind === "query" ? { kind: "read", sql: meta.sql, params: meta.params } : meta;
  }
  const split = splitSql(text);
  if (split.error !== undefined) return { kind: "note", message: split.error };
  const parts = split.parts;
  if (parts.length === 0) return { kind: "empty" };
  const bad = refusal(parts, writesOn, 0);
  if (bad) return { kind: "note", message: bad };
  if (!writesOn || !parts.some(looksWrite)) return { kind: "read", sql: text, params: [] };
  let keyword = "";
  let needsName = false;
  let removes = false;
  for (const p of parts) {
    const c = classify(p);
    if (!c.destructive) continue;
    needsName = true;
    if (keyword === "") keyword = c.verb;
    const lower = stripSql(p).toLowerCase();
    removes =
      removes ||
      /\b(drop|truncate|revoke)\b/.test(lower) ||
      ((c.verb === "DELETE" || c.verb === "UPDATE") && !c.hasWhere) ||
      (c.verb === "WITH" && /\bdelete\b/.test(lower) && !c.hasWhere);
  }
  return { kind: "write", sql: text, count: parts.length, needsName, removes, keyword };
}
