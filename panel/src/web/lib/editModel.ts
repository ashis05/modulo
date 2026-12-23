import type { DbCell, DbResultBody } from "@shared/contracts";
import { MAX_BATCH_EDITS, MAX_VALUE_BYTES, type RowEdit } from "@shared/editSql";

// Pending edits of the Tables grid, as plain data and pure functions (unit tested).
//
// Edits are keyed by the row's primary-key values, never by row index: a sort, a page change
// or a refetch moves rows. A pending change never touches the loaded rows; the page merges
// them for display (applyUpdates) and the API receives structured RowEdits (toEdits), never SQL.

export type PendingChange = { old: string | null; value: string | null };
export type PendingUpdate = {
  rk: string; // the row key (see gridModel.rowKey)
  key: Record<string, string>; // primary-key values as loaded
  changes: Record<string, PendingChange>;
};
export type PendingInsert = { id: number; values: Record<string, string | null> };
export type PendingDelete = { rk: string; key: Record<string, string> };
export type Pending = {
  updates: PendingUpdate[];
  inserts: PendingInsert[];
  deletes: PendingDelete[];
  nextId: number;
};

export const emptyPending = (): Pending => ({ updates: [], inserts: [], deletes: [], nextId: 1 });

// Edited cells plus new rows plus deleted rows: what the bar calls "changes".
export function changeCount(p: Pending): number {
  let n = p.inserts.length + p.deletes.length;
  for (const u of p.updates) n += Object.keys(u.changes).length;
  return n;
}

// Rows touched, which is what the cap of 50 counts (one statement per row).
export const rowCount = (p: Pending): number =>
  p.updates.length + p.inserts.length + p.deletes.length;

export const overCap = (p: Pending): boolean => rowCount(p) > MAX_BATCH_EDITS;

export const isEmpty = (p: Pending): boolean => rowCount(p) === 0;

// A cell value as the guard compares it. Postgres writes a boolean as t or f on the wire but
// casts it to text as true or false, and the guard is a text comparison.
export function guardText(type: string, v: string | null): string | null {
  if (v === null) return null;
  if (type.toLowerCase() === "bool") return v === "t" ? "true" : v === "f" ? "false" : v;
  return v;
}

export const cellValue = (c: DbCell | undefined): string | null =>
  c?.v === undefined || c.v === null ? null : c.v;

// Set one cell of an existing row. Setting it back to its loaded value removes the change.
export function editCell(
  p: Pending,
  row: { rk: string; key: Record<string, string> },
  column: string,
  old: string | null,
  value: string | null,
): Pending {
  const at = p.updates.findIndex((u) => u.rk === row.rk);
  const cur = at >= 0 ? p.updates[at] : undefined;
  const changes = { ...(cur?.changes ?? {}) };
  if (value === old) delete changes[column];
  else changes[column] = { old, value };
  const updates = p.updates.filter((u) => u.rk !== row.rk);
  if (Object.keys(changes).length > 0) {
    const next: PendingUpdate = { rk: row.rk, key: row.key, changes };
    if (at >= 0) updates.splice(at, 0, next);
    else updates.push(next);
  }
  return { ...p, updates };
}

export function addInsert(p: Pending, values: Record<string, string | null> = {}): Pending {
  return { ...p, inserts: [...p.inserts, { id: p.nextId, values }], nextId: p.nextId + 1 };
}

export function editNewCell(p: Pending, id: number, column: string, value: string | null): Pending {
  return {
    ...p,
    inserts: p.inserts.map((i) =>
      i.id === id ? { ...i, values: { ...i.values, [column]: value } } : i,
    ),
  };
}

export function removeInsert(p: Pending, id: number): Pending {
  return { ...p, inserts: p.inserts.filter((i) => i.id !== id) };
}

// Mark a row deleted (dropping its pending cell edits), or unmark it.
export function toggleDelete(
  p: Pending,
  row: { rk: string; key: Record<string, string> },
): Pending {
  if (p.deletes.some((d) => d.rk === row.rk)) {
    return { ...p, deletes: p.deletes.filter((d) => d.rk !== row.rk) };
  }
  return {
    ...p,
    updates: p.updates.filter((u) => u.rk !== row.rk),
    deletes: [...p.deletes, { rk: row.rk, key: row.key }],
  };
}

// The primary-key values of a loaded row, or null when one is missing or NULL.
export function keyOf(
  row: DbCell[],
  columns: { name: string }[],
  primaryKey: readonly string[],
): Record<string, string> | null {
  const key: Record<string, string> = {};
  for (const k of primaryKey) {
    const i = columns.findIndex((c) => c.name === k);
    const v = i >= 0 ? cellValue(row[i]) : null;
    if (v === null) return null;
    key[k] = v;
  }
  return key;
}

// The order statements run in, and what the user calls each one in an error.
export type EditLabel = { kind: RowEdit["kind"]; text: string };

const keyText = (key: Record<string, string>) =>
  Object.entries(key)
    .map(([k, v]) => `${k} = ${v.length > 40 ? `${v.slice(0, 40)}…` : v}`)
    .join(", ");

// Updates first, then inserts, then deletes: a row that is both inserted and deleted cannot
// exist (deleting a new row removes it), so the order never matters for correctness.
export function toEdits(
  p: Pending,
  typeOf: (column: string) => string = () => "",
): { edits: RowEdit[]; labels: EditLabel[] } {
  const edits: RowEdit[] = [];
  const labels: EditLabel[] = [];
  for (const u of p.updates) {
    edits.push({
      kind: "update",
      key: u.key,
      changes: Object.entries(u.changes).map(([column, c]) => ({
        column,
        old: guardText(typeOf(column), c.old),
        value: c.value,
      })),
    });
    labels.push({ kind: "update", text: `the row where ${keyText(u.key)}` });
  }
  p.inserts.forEach((ins, n) => {
    edits.push({
      kind: "insert",
      values: Object.entries(ins.values).map(([column, value]) => ({ column, value })),
    });
    labels.push({ kind: "insert", text: `new row ${n + 1}` });
  });
  for (const d of p.deletes) {
    edits.push({ kind: "delete", key: d.key });
    labels.push({ kind: "delete", text: `the row where ${keyText(d.key)} (delete)` });
  }
  return { edits, labels };
}

// The pending value of a cell, if any (for the merged view).
export function pendingValue(
  u: PendingUpdate | undefined,
  column: string,
): string | null | undefined {
  const c = u?.changes[column];
  return c ? c.value : undefined;
}

// What a failed Apply says. The agent rolled the whole batch back, so nothing was applied.
export type ApplyFailure = {
  message: string;
  statement: number | null; // index into toEdits(), when one statement failed
};

const REASON: Record<string, string> = {
  row_changed: "The row changed or was removed since you loaded it. Refresh and try again.",
  duplicate_key: "That would duplicate a key that must be unique.",
  foreign_key:
    "That conflicts with a foreign key: another table still points at this row, or the value points at no row.",
  not_null: "A column that can't be empty has no value.",
  check: "A value breaks a check on the table.",
  generated_column: "A generated column can't be written.",
  no_permission: "The database refuses this change for the modulo login.",
};

// Returns null when the body shows a clean success.
export function describeFailure(body: DbResultBody, labels: EditLabel[]): ApplyFailure | null {
  const err = body.error;
  if (!err) return null;
  const at = body.failed_statement ?? null;
  const label = at !== null ? labels[at] : undefined;
  const why =
    (err.reason && REASON[err.reason]) || err.message || "The database refused the change.";
  const where = label ? `Failed at ${label.text}: ` : "";
  const code = err.sqlstate ? ` (${err.sqlstate})` : "";
  return {
    message: `${where}${why}${code} Nothing was applied.`,
    statement: at,
  };
}

// A value larger than the batch limit can't be applied. Cells the agent cut at 8 KiB are
// read-only already; this guards a long typed or pasted value.
export const valueTooLarge = (v: string | null): boolean =>
  v !== null && new TextEncoder().encode(v).length > MAX_VALUE_BYTES;

// "3 cells in 2 rows changed, 1 new row, 1 row deleted" for the review dialog.
export function summary(p: Pending): string {
  const parts: string[] = [];
  const cells = p.updates.reduce((n, u) => n + Object.keys(u.changes).length, 0);
  if (cells > 0)
    parts.push(
      `${cells} ${cells === 1 ? "cell" : "cells"} in ${p.updates.length} ${p.updates.length === 1 ? "row" : "rows"}`,
    );
  if (p.inserts.length > 0)
    parts.push(`${p.inserts.length} new ${p.inserts.length === 1 ? "row" : "rows"}`);
  if (p.deletes.length > 0)
    parts.push(`${p.deletes.length} ${p.deletes.length === 1 ? "row" : "rows"} deleted`);
  return parts.join(", ");
}
