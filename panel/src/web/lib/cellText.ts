import type { DbCell } from "@shared/contracts";

// What a cell shows before it is cut for a grid. Pure, so it is tested.

export const CELL_CUT = 200;

const NUMERIC =
  /^(int|integer|bigint|smallint|serial|bigserial|numeric|decimal|real|double|float|money|oid)/i;
export const isNumericType = (t: string) => NUMERIC.test(t.replace(/^_/, ""));

export function cellText(cell: DbCell): { text: string; kind: "null" | "text" | "binary" } {
  if (cell.v === undefined || cell.v === null) return { text: "NULL", kind: "null" };
  return { text: cell.v, kind: cell.b ? "binary" : "text" };
}
