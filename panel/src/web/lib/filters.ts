import type { DbFilter } from "@shared/contracts";

// Filter rows and limits for the table browser. Values are only ever sent as bound
// parameters inside the sealed request body; they are never put in the URL
// and never stored.

export const MAX_FILTERS = 10;
export const MAX_IN_VALUES = 20;

export const FILTER_OPS = [
  { value: "eq", label: "=" },
  { value: "ne", label: "≠" },
  { value: "lt", label: "<" },
  { value: "le", label: "≤" },
  { value: "gt", label: ">" },
  { value: "ge", label: "≥" },
  { value: "contains", label: "contains" },
  { value: "starts_with", label: "starts with" },
  { value: "in", label: "in (a, b, c)" },
  { value: "is_null", label: "is NULL" },
  { value: "not_null", label: "is not NULL" },
] as const;

export type FilterRow = { id: number; column: string; op: string; value: string };

const NO_VALUE = new Set(["is_null", "not_null"]);
export const needsValue = (op: string) => !NO_VALUE.has(op);

// Rows with no column are dropped. A row that needs a value and has none is
// dropped too (an empty box means "not filled in yet", not "equals empty").
export function buildFilters(rows: FilterRow[]): DbFilter[] {
  const out: DbFilter[] = [];
  for (const r of rows) {
    if (!r.column) continue;
    if (!needsValue(r.op)) {
      out.push({ column: r.column, op: r.op });
    } else if (r.op === "in") {
      const values = r.value
        .split(",")
        .map((v) => v.trim())
        .filter((v) => v !== "")
        .slice(0, MAX_IN_VALUES);
      if (values.length > 0) out.push({ column: r.column, op: "in", values });
    } else if (r.value !== "") {
      out.push({ column: r.column, op: r.op, value: r.value });
    }
  }
  return out.slice(0, MAX_FILTERS);
}
