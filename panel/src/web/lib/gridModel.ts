import type { DbCell, DbColumn, DbSchemaTable } from "@shared/contracts";
import { CELL_CUT, cellText, isNumericType } from "./cellText";

// Pure helpers behind the Tables grid (GridSheet): what a cell shows, the keyboard model,
// range selection, TSV and CSV text, and which cells and tables are read-only.
// Nothing here touches the DOM, so all of it is unit tested.
//
// Positions: r is the row index inside the loaded page, c is the index of a *visible data
// column*. r = -1 is the header row. The checkbox and row-number gutters are not cells.

// ---- what a cell shows ----------------------------------------------------------

export type CellView = {
  kind: "null" | "text" | "binary";
  text: string; // what is drawn (cut at CELL_CUT characters)
  full: string; // the whole value, for the inspector and for copying
  cut: boolean; // text is shorter than full
  truncated: boolean; // the agent cut the value at 8 KiB
};

export function cellView(cell: DbCell | undefined): CellView {
  const { text, kind } = cellText(cell ?? {});
  if (kind === "null") return { kind, text, full: "", cut: false, truncated: false };
  const cut = text.length > CELL_CUT;
  return {
    kind,
    text: cut ? `${text.slice(0, CELL_CUT)}…` : text,
    full: text,
    cut,
    truncated: cell?.t === true,
  };
}

// The text of a cell for copy and export: NULL is empty, everything else is the value.
export function plainText(cell: DbCell | undefined): string {
  return cell?.v === undefined || cell.v === null ? "" : cell.v;
}

// ---- positions, keyboard model and ranges --------------------------------------

export type Pos = { r: number; c: number };
export type NavState = { active: Pos; anchor: Pos | null };
export type NavKey = { key: string; shift: boolean; ctrl: boolean };
export type NavDims = { rows: number; cols: number; page: number; readOnly: boolean };
export type NavAction = "toggle-row" | "select-rows" | "copy" | "inspect" | "edit" | "sort";
export type NavResult = { state: NavState; handled: boolean; action?: NavAction };

const clamp = (n: number, lo: number, hi: number) => Math.max(lo, Math.min(hi, n));

export function clampPos(p: Pos, d: Pick<NavDims, "rows" | "cols">): Pos {
  if (d.cols <= 0) return { r: -1, c: 0 };
  return { r: clamp(p.r, -1, d.rows - 1), c: clamp(p.c, 0, d.cols - 1) };
}

// The grid keyboard model. Tab is never
// handled: it leaves the grid. Shift extends a rectangular range, except from the header row.
export function navigate(s: NavState, k: NavKey, d: NavDims): NavResult {
  const keep: NavResult = { state: s, handled: false };
  if (d.cols <= 0) return keep;
  const { r, c } = s.active;
  const lastRow = d.rows - 1;
  const page = Math.max(1, d.page);
  const mod = k.ctrl;
  let to: Pos | null = null;
  switch (k.key) {
    case "ArrowDown":
      to = { r: r + 1, c };
      break;
    case "ArrowUp":
      to = { r: r - 1, c };
      break;
    case "ArrowRight":
      to = { r, c: c + 1 };
      break;
    case "ArrowLeft":
      to = { r, c: c - 1 };
      break;
    case "Home":
      to = mod ? { r: 0, c: 0 } : { r, c: 0 };
      break;
    case "End":
      to = mod ? { r: lastRow, c: d.cols - 1 } : { r, c: d.cols - 1 };
      break;
    case "PageDown":
      to = { r: r + page, c };
      break;
    case "PageUp":
      to = { r: r < 0 ? -1 : Math.max(0, r - page), c };
      break;
    default:
      break;
  }
  if (to) {
    let next = clampPos(to, d);
    // From a body row, a horizontal move or Page/Home/End never goes up into the header.
    if (r >= 0 && next.r < 0 && k.key !== "ArrowUp") next = { ...next, r: 0 };
    if (d.rows === 0) next = { r: -1, c: next.c };
    const extend = k.shift && next.r >= 0 && r >= 0;
    const anchor = extend ? (s.anchor ?? s.active) : null;
    return { state: { active: next, anchor }, handled: true };
  }
  if (k.key === " ") {
    if (r < 0) return keep;
    return { state: s, handled: true, action: k.shift ? "select-rows" : "toggle-row" };
  }
  if (k.key === "Enter" || k.key === "F2") {
    if (r < 0) return k.key === "Enter" ? { state: s, handled: true, action: "sort" } : keep;
    if (k.key === "Enter" && k.shift) return { state: s, handled: true, action: "inspect" };
    return { state: s, handled: true, action: d.readOnly ? "inspect" : "edit" };
  }
  if (k.key === "Escape") {
    if (!s.anchor) return keep;
    return { state: { active: s.active, anchor: null }, handled: true };
  }
  if (mod && k.key.toLowerCase() === "c" && r >= 0) {
    return { state: s, handled: true, action: "copy" };
  }
  return keep;
}

export type Rect = { r1: number; r2: number; c1: number; c2: number };

// The rectangle of selected cells: the active cell alone, or anchor to active.
export function rectOf(s: NavState): Rect | null {
  if (s.active.r < 0) return null;
  const a = s.anchor ?? s.active;
  return {
    r1: Math.min(a.r, s.active.r),
    r2: Math.max(a.r, s.active.r),
    c1: Math.min(a.c, s.active.c),
    c2: Math.max(a.c, s.active.c),
  };
}

export const rectCells = (q: Rect): number => (q.r2 - q.r1 + 1) * (q.c2 - q.c1 + 1);

// Row indexes between the last toggled row and this one, both included (Shift+Space, Shift+click).
export function rowSpan(last: number | null, at: number): number[] {
  const from = last === null ? at : Math.min(last, at);
  const to = last === null ? at : Math.max(last, at);
  return Array.from({ length: to - from + 1 }, (_, i) => from + i);
}

// ---- text out: TSV for copy, CSV for export -------------------------------------

const tsvField = (s: string) => (/[\t\n\r"]/.test(s) ? `"${s.replaceAll('"', '""')}"` : s);

// Spreadsheet-style TSV of a rectangle of cells (a value with a tab or newline is quoted).
export function rectToTsv(rows: DbCell[][], q: Rect): string {
  const lines: string[] = [];
  for (let r = q.r1; r <= q.r2; r++) {
    const fields: string[] = [];
    for (let c = q.c1; c <= q.c2; c++) fields.push(tsvField(plainText(rows[r]?.[c])));
    lines.push(fields.join("\t"));
  }
  return lines.join("\n");
}

const csvField = (s: string) => (/[",\r\n]/.test(s) ? `"${s.replaceAll('"', '""')}"` : s);

// RFC 4180 CSV: the column names, then each row. NULL is an empty field. Values are never
// changed (no formula prefix), and binary cells stay base64.
export function toCsv(columns: { name: string }[], rows: DbCell[][]): string {
  const head = columns.map((c) => csvField(c.name)).join(",");
  const body = rows.map((row) => columns.map((_, i) => csvField(plainText(row[i]))).join(","));
  return `${[head, ...body].join("\r\n")}\r\n`;
}

export function csvFileName(schema: string, table: string): string {
  const safe = (s: string) => s.replace(/[^\w.-]+/g, "_");
  return `${safe(schema)}.${safe(table)}.csv`;
}

// count, and sum and average of the numeric cells, for the status bar.
export function rectStats(
  rows: DbCell[][],
  columns: DbColumn[],
  q: Rect,
): { count: number; numeric: number; sum: number; avg: number } {
  let numeric = 0;
  let sum = 0;
  for (let r = q.r1; r <= q.r2; r++) {
    for (let c = q.c1; c <= q.c2; c++) {
      const col = columns[c];
      const v = rows[r]?.[c]?.v;
      if (!col || !isNumericType(col.type) || v === undefined || v === null) continue;
      const n = Number(v);
      if (Number.isFinite(n)) {
        numeric++;
        sum += n;
      }
    }
  }
  return { count: rectCells(q), numeric, sum, avg: numeric > 0 ? sum / numeric : 0 };
}

// ---- columns ----------------------------------------------------------------------

export const MIN_COL = 64;
export const MAX_COL = 640;
export const clampWidth = (w: number) => clamp(Math.round(w), MIN_COL, MAX_COL);

// A starting width from the column type, widened for a long name.
export function defaultWidth(col: DbColumn, isKey: boolean): number {
  const t = col.type.toLowerCase().replace(/^_/, "");
  let w = 160;
  if (isNumericType(t)) w = isKey ? 80 : 110;
  else if (t === "bool" || t === "boolean") w = 96;
  else if (t === "uuid") w = 270;
  else if (t.startsWith("timestamp")) w = 190;
  else if (t === "date" || t === "time" || t === "timetz") w = 130;
  else if (t === "json" || t === "jsonb") w = 230;
  else if (t === "text" || t.startsWith("varchar") || t.startsWith("character")) w = 240;
  return clampWidth(Math.max(w, col.name.length * 8 + 64));
}

// ---- which rows and cells are read-only ---------------------------------------------

export type Editability = { editable: boolean; reason?: string };

const EDITABLE_KINDS = new Set(["table", "partitioned"]);

// Read-only when there is no primary key, the relation is a view, or a key column is not
// among the loaded columns (column privileges can hide it).
export function tableEditability(
  table: Pick<DbSchemaTable, "kind" | "primary_key"> | null | undefined,
  loaded: { name: string }[],
): Editability {
  if (!table) return { editable: false, reason: "Loading the table." };
  if (!EDITABLE_KINDS.has(table.kind)) {
    return { editable: false, reason: `This is a ${table.kind}, so its rows are read-only.` };
  }
  const pk = table.primary_key ?? [];
  if (pk.length === 0) {
    return { editable: false, reason: "This table has no primary key, so its rows are read-only." };
  }
  const names = new Set(loaded.map((c) => c.name));
  if (!pk.every((k) => names.has(k))) {
    return {
      editable: false,
      reason: "A primary key column is not readable, so rows are read-only.",
    };
  }
  return { editable: true };
}

export function cellReadOnlyReason(
  col: DbColumn,
  cell: DbCell | undefined,
  primaryKey: readonly string[],
): string | null {
  if (primaryKey.includes(col.name)) return "Primary key cells are read-only.";
  if (cell?.t) return "This value is cut at 8 KB, so it can't be edited.";
  if (cell?.b) return "Binary values can't be edited here.";
  return null;
}

// A stable key for a row: its primary-key values when they are all loaded, else its position.
export function rowKey(row: DbCell[], keyIdx: readonly number[], position: number): string {
  if (keyIdx.length === 0) return `#${position}`;
  const parts: string[] = [];
  for (const i of keyIdx) {
    const v = row[i]?.v;
    parts.push(v === undefined || v === null ? "\u0000" : v);
  }
  return parts.join("\u001f");
}
