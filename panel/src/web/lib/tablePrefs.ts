import { z } from "zod";
import { MAX_FILTERS } from "./filters";
import { MAX_SORTS, PAGE_SIZES } from "./queryModel";

// What the Tables page remembers in localStorage, per database and table: the saved views and
// the column settings (hidden, order). Whatever is read back is validated with zod; a bad or
// foreign value is ignored and the page starts clean. Row data is never stored here, only the
// shape of a query. A saved filter value is stored, because the user chose to save the view.

export const MAX_VIEWS = 20;
const MAX_COLS = 512;

const filter = z.object({
  column: z.string().min(1).max(128),
  op: z.enum([
    "eq",
    "ne",
    "lt",
    "le",
    "gt",
    "ge",
    "contains",
    "starts_with",
    "is_null",
    "not_null",
    "in",
  ]),
  value: z.string().max(1024).optional(),
  values: z.array(z.string().max(1024)).max(20).optional(),
});

const sortKey = z.object({
  column: z.string().min(1).max(128),
  dir: z.enum(["asc", "desc"]),
});

const colNames = z.array(z.string().min(1).max(128)).max(MAX_COLS);

export const savedViewSchema = z.object({
  name: z.string().trim().min(1).max(60),
  filters: z.array(filter).max(MAX_FILTERS),
  sort: z.array(sortKey).max(MAX_SORTS),
  hidden: colNames,
  order: colNames.optional(),
  pageSize: z
    .number()
    .refine((n) => (PAGE_SIZES as readonly number[]).includes(n))
    .optional(),
});
export type SavedView = z.infer<typeof savedViewSchema>;

export const columnPrefsSchema = z.object({ hidden: colNames, order: colNames });
export type ColumnPrefs = z.infer<typeof columnPrefsSchema>;
export const NO_PREFS: ColumnPrefs = { hidden: [], order: [] };

type Store = Pick<Storage, "getItem" | "setItem" | "removeItem">;

const base = (scope: string, schema: string, table: string) =>
  `modulo:tables:${scope}:${schema}.${table}`;
export const viewsKey = (scope: string, schema: string, table: string) =>
  `${base(scope, schema, table)}:views`;
export const prefsKey = (scope: string, schema: string, table: string) =>
  `${base(scope, schema, table)}:cols`;

function readJson(store: Store, key: string): unknown {
  try {
    const raw = store.getItem(key);
    return raw === null ? undefined : JSON.parse(raw);
  } catch {
    return undefined; // missing, blocked, or not JSON
  }
}

// One bad entry does not lose the others.
export function parseViews(raw: unknown): SavedView[] {
  if (!Array.isArray(raw)) return [];
  const out: SavedView[] = [];
  for (const item of raw) {
    const r = savedViewSchema.safeParse(item);
    if (r.success && !out.some((v) => v.name === r.data.name)) out.push(r.data);
    if (out.length >= MAX_VIEWS) break;
  }
  return out;
}

export const parsePrefs = (raw: unknown): ColumnPrefs => {
  const r = columnPrefsSchema.safeParse(raw);
  return r.success ? r.data : NO_PREFS;
};

export const loadViews = (store: Store, key: string): SavedView[] =>
  parseViews(readJson(store, key));

export const loadPrefs = (store: Store, key: string): ColumnPrefs =>
  parsePrefs(readJson(store, key));

function write(store: Store, key: string, value: unknown): boolean {
  try {
    store.setItem(key, JSON.stringify(value));
    return true;
  } catch {
    return false; // quota or blocked: the choice just is not remembered
  }
}

export const saveViews = (store: Store, key: string, views: SavedView[]) =>
  write(store, key, views.slice(0, MAX_VIEWS));

export const savePrefs = (store: Store, key: string, prefs: ColumnPrefs) =>
  write(store, key, prefs);

// A view with the same name is replaced; a new one goes last.
export function upsertView(views: SavedView[], v: SavedView): SavedView[] {
  const i = views.findIndex((x) => x.name === v.name);
  if (i >= 0) return views.map((x, j) => (j === i ? v : x));
  return views.length >= MAX_VIEWS ? views : [...views, v];
}

// Columns to show, in order. `order` names come first (those the table still has), then the
// rest in table order. Hidden names are dropped, but never all of them.
export function visibleColumns<T extends { name: string }>(all: T[], prefs: ColumnPrefs): T[] {
  const byName = new Map(all.map((c) => [c.name, c]));
  const ordered: T[] = [];
  for (const n of prefs.order) {
    const c = byName.get(n);
    if (c && !ordered.includes(c)) ordered.push(c);
  }
  for (const c of all) if (!ordered.includes(c)) ordered.push(c);
  const hidden = new Set(prefs.hidden);
  const shown = ordered.filter((c) => !hidden.has(c.name));
  return shown.length > 0 ? shown : ordered;
}

export function moveColumn(order: string[], all: string[], name: string, by: -1 | 1): string[] {
  const full = [...order.filter((n) => all.includes(n)), ...all.filter((n) => !order.includes(n))];
  const i = full.indexOf(name);
  const j = i + by;
  if (i < 0 || j < 0 || j >= full.length) return full;
  const a = full[i];
  const b = full[j];
  if (a === undefined || b === undefined) return full;
  full[i] = b;
  full[j] = a;
  return full;
}
