import type { DbFilter, DbSort } from "@shared/contracts";
import { FILTER_OPS, MAX_FILTERS, MAX_IN_VALUES, needsValue } from "./filters";

// Filter and sort chips of the Tables page, and how they map onto the existing
// pg.rows and pg.count requests. No API change: this is only the request body.

export const PAGE_SIZES = [25, 50, 100, 200] as const;
export type PageSize = (typeof PAGE_SIZES)[number];
export const DEFAULT_PAGE_SIZE: PageSize = 50;
export const MAX_SORTS = 3;
export { MAX_FILTERS };

export type SortDir = "asc" | "desc";
export type SortKey = { column: string; dir: SortDir };

export const opLabel = (op: string): string => FILTER_OPS.find((o) => o.value === op)?.label ?? op;

// A new filter from what the user typed, or null when it is not complete yet. `in` takes a
// comma-separated list; an empty value is "not filled in", never "equals empty".
export function makeFilter(column: string, op: string, raw: string): DbFilter | null {
  if (!column || !FILTER_OPS.some((o) => o.value === op)) return null;
  if (!needsValue(op)) return { column, op };
  if (op === "in") {
    const values = raw
      .split(",")
      .map((v) => v.trim())
      .filter((v) => v !== "")
      .slice(0, MAX_IN_VALUES);
    return values.length > 0 ? { column, op, values } : null;
  }
  return raw === "" ? null : { column, op, value: raw };
}

export function filterValueText(f: DbFilter): string {
  if (f.op === "in") return (f.values ?? []).join(", ");
  return needsValue(f.op) ? (f.value ?? "") : "";
}

export function addFilter(list: DbFilter[], f: DbFilter): DbFilter[] {
  return list.length >= MAX_FILTERS ? list : [...list, f];
}

// Header click. Plain: this column alone, asc, then desc, then off. Shift (additive): add to
// or cycle inside the list of sort keys, at most MAX_SORTS.
export function toggleSort(sorts: SortKey[], column: string, additive: boolean): SortKey[] {
  const at = sorts.findIndex((s) => s.column === column);
  const next = (d: SortDir | undefined): SortDir | null =>
    d === undefined ? "asc" : d === "asc" ? "desc" : null;
  if (!additive) {
    const only = sorts.length === 1 && at === 0;
    const d = next(only ? sorts[0]?.dir : undefined);
    return d ? [{ column, dir: d }] : [];
  }
  if (at < 0) return sorts.length >= MAX_SORTS ? sorts : [...sorts, { column, dir: "asc" }];
  const d = next(sorts[at]?.dir);
  if (!d) return sorts.filter((_, i) => i !== at);
  return sorts.map((s, i) => (i === at ? { column, dir: d } : s));
}

export function flipSort(sorts: SortKey[], index: number): SortKey[] {
  return sorts.map((s, i) => (i === index ? { ...s, dir: s.dir === "asc" ? "desc" : "asc" } : s));
}

export const sortDirOf = (sorts: SortKey[], column: string): SortDir | null =>
  sorts.find((s) => s.column === column)?.dir ?? null;

// Filters and sorts that name a column the table does not have (a saved view from before a
// migration) are dropped, so the request is never refused for them.
export function pruneToColumns<T extends { column: string }>(items: T[], names: string[]): T[] {
  const have = new Set(names);
  return items.filter((i) => have.has(i.column));
}

export type Target = { schema: string; table: string };

export function rowsRequest(
  t: Target,
  filters: DbFilter[],
  sorts: SortKey[],
  page: number,
  pageSize: PageSize,
) {
  return {
    op: "pg.rows" as const,
    schema: t.schema,
    table: t.table,
    filters: filters.slice(0, MAX_FILTERS),
    sort: sorts.slice(0, MAX_SORTS).map((s): DbSort => ({ column: s.column, dir: s.dir })),
    page: Math.max(0, Math.floor(page)),
    pageSize,
  };
}

export function countRequest(t: Target, filters: DbFilter[]) {
  return {
    op: "pg.count" as const,
    schema: t.schema,
    table: t.table,
    filters: filters.slice(0, MAX_FILTERS),
  };
}
