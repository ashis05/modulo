import type { DbCell, DbColumn } from "@shared/contracts";
import { IconArrowDown, IconDownload, IconKey, IconX } from "@tabler/icons-react";
import { useVirtualizer } from "@tanstack/react-virtual";
import {
  memo,
  type ReactNode,
  useCallback,
  useEffect,
  useLayoutEffect,
  useMemo,
  useRef,
  useState,
} from "react";
import { isNumericType } from "../lib/cellText";
import "../styles/grid-edit.css";
import { formatCount } from "../lib/dbRequest";
import { downloadCsv as download } from "../lib/download";
import {
  type CellView,
  cellReadOnlyReason,
  cellView,
  clampPos,
  clampWidth,
  csvFileName,
  defaultWidth,
  type NavDims,
  type NavState,
  navigate,
  type Rect,
  rectCells,
  rectOf,
  rectStats,
  rectToTsv,
  rowKey,
  rowSpan,
  toCsv,
} from "../lib/gridModel";
import { type SortKey, sortDirOf } from "../lib/queryModel";
import { CellEditor, type EditDone } from "./CellEditor";
import { Modal } from "./Dialog";
import { Btn, cx, ico } from "./ui";

// The Tables grid. A native <table role="grid"> with a roving tabindex, fixed layout with a
// <colgroup> (a resize only touches one <col>), rows windowed by @tanstack/react-virtual and
// memoised, so a move of the active cell re-renders only the rows that change.
// Every value is a React text node, never HTML: row data is untrusted.
// Sizes are applied through the CSSOM (ref callbacks), not style attributes, so the strict CSP holds.

const NO_KEYS: readonly string[] = [];
const ROW_H = 32;
const HEAD_H = 44;
const OVERSCAN = 10;

const setWidth = (px: number) => (el: HTMLElement | null) => {
  if (el) el.style.width = `${px}px`;
};
const setHeight = (px: number) => (el: HTMLElement | null) => {
  if (el) el.style.height = `${px}px`;
};

type ColInfo = { name: string; type: string; numeric: boolean; key: boolean };

// Editing. The page merges its pending edits into `rows` and describes them here, so
// the grid only draws marks and runs the in-cell editor; it never decides what is allowed to be
// written (the API and the agent do).
export type RowMark = {
  kind?: "new" | "deleted";
  edited: readonly number[]; // visible column indexes with a pending change
  failed?: boolean; // the statement that failed the last Apply
};
export const NO_MARK: RowMark = { edited: [] };

export type GridEditing = {
  marks: readonly RowMark[]; // aligned with rows
  leading: number; // new rows come first in rows
  rowKeys: readonly string[]; // aligned with rows: primary-key based, "+n" for a new row
  onCommit: (r: number, c: number, value: string | null) => void;
};

type EditApi = { finish: (r: number, c: number, d: EditDone) => void };

// ---- one body row (memoised) ----------------------------------------------------------

type RowProps = {
  row: DbCell[];
  r: number;
  abs: number; // number shown in the gutter, 1-based
  cols: ColInfo[];
  checked: boolean;
  selectable: boolean;
  activeC: number; // the active column when this row holds the active cell, else -1
  c1: number; // selected column range in this row, -1 when none
  c2: number;
  inRange: boolean; // this row is within the selected rows (highlights the number)
  mark: RowMark;
  editC: number; // the column being edited in this row, else -1
  ed: EditApi | null;
  newRow: boolean;
  lockedRow: boolean; // marked deleted: no cell edits
  allowKey: boolean; // primary-key cells are editable (a new row)
  rowLabel: string;
};

const Cell = memo(function Cell({
  cell,
  col,
  r,
  c,
  active,
  selected,
  readOnly,
  edited,
  editing,
  ed,
  note,
  rowLabel,
}: {
  cell: DbCell | undefined;
  col: ColInfo;
  r: number;
  c: number;
  active: boolean;
  selected: boolean;
  readOnly: string | null;
  edited: boolean;
  editing: boolean;
  ed: EditApi | null;
  note: string | null; // screen-reader text for the row's state, on its first cell
  rowLabel: string;
}) {
  const v: CellView = cellView(cell);
  return (
    // biome-ignore lint/a11y/useAriaPropsSupportedByRole: a cell of role="grid" is a gridcell, which supports aria-readonly
    <td
      data-r={r}
      data-c={c}
      tabIndex={active && !editing ? 0 : -1}
      title={v.full.length > 24 ? v.full.slice(0, 600) : (readOnly ?? undefined)}
      aria-readonly={readOnly ? true : undefined}
      className={cx(
        c === 0 && "frz",
        col.numeric && "r",
        selected && "sel",
        edited && "ed",
        editing && "ed-open",
      )}
    >
      {editing && ed ? (
        <CellEditor
          type={col.type}
          column={col.name}
          rowLabel={rowLabel}
          initial={cell?.v === undefined || cell.v === null ? null : cell.v}
          onDone={(d) => ed.finish(r, c, d)}
        />
      ) : v.kind === "null" ? (
        <span className="null">NULL</span>
      ) : (
        <>
          {v.kind === "binary" && <span className="gs-tag">binary </span>}
          <span className={col.numeric ? "c-n" : "c-t"}>{v.text}</span>
          {v.truncated && <span className="gs-tag"> (cut at 8 KB)</span>}
        </>
      )}
      {edited && !editing && <span className="gs-sr"> (pending change)</span>}
      {note && <span className="gs-sr"> ({note})</span>}
    </td>
  );
});

const GridRow = memo(function GridRow(p: RowProps) {
  const { row, r, cols } = p;
  return (
    <tr
      aria-rowindex={p.abs + 1}
      aria-selected={p.selectable ? p.checked : undefined}
      data-r={r}
      className={cx(
        p.checked && "chk",
        p.mark.kind === "new" && "nw",
        p.mark.kind === "deleted" && "del",
        p.mark.failed && "bad",
      )}
    >
      {p.selectable && (
        <td className="ckc">
          <input
            type="checkbox"
            className="cb"
            data-r={r}
            checked={p.checked}
            tabIndex={-1}
            aria-label={`Select row ${p.abs}`}
            onChange={() => {}}
          />
        </td>
      )}
      <td className={cx("rn", p.inRange && "hl")} data-rn={r} aria-hidden="true">
        {p.newRow ? "+" : p.abs}
      </td>
      {cols.map((col, c) => (
        <Cell
          key={col.name}
          cell={row[c]}
          col={col}
          r={r}
          c={c}
          active={p.activeC === c}
          selected={p.c1 >= 0 && c >= p.c1 && c <= p.c2}
          readOnly={
            p.lockedRow
              ? "This row is marked for deletion."
              : cellReadOnlyReason(
                  { name: col.name, type: col.type },
                  row[c],
                  col.key && !p.allowKey ? [col.name] : [],
                )
          }
          edited={p.mark.edited.includes(c)}
          editing={p.editC === c}
          ed={p.ed}
          note={
            c === 0
              ? p.mark.kind === "new"
                ? "new row"
                : p.mark.kind === "deleted"
                  ? "marked for deletion"
                  : p.mark.failed
                    ? "this row's change failed"
                    : null
              : null
          }
          rowLabel={p.rowLabel}
        />
      ))}
    </tr>
  );
});

// ---- the grid ---------------------------------------------------------------------------

export type GridSheetProps = {
  label: string;
  columns: DbColumn[];
  rows: DbCell[][];
  rowOffset?: number; // how many rows come before this page
  totalRows?: number | null; // known or estimated total, for the screen reader
  readOnly?: boolean; // true unless `editing` is given
  editing?: GridEditing;
  // Why the grid is read-only, shown in the status bar (no primary key, a view, a role).
  readOnlyNote?: string;
  // The pending-changes bar, drawn under the status line.
  pendingBar?: ReactNode;
  keyColumns?: readonly string[];
  sort?: SortKey[];
  onSort?: (column: string, additive: boolean) => void;
  selection?: ReadonlySet<string>;
  onSelectionChange?: (next: Set<string>) => void;
  schema?: string;
  table?: string;
  // Extra bulk-bar buttons (Duplicate, Delete, later). Not rendered by the read-only page.
  bulkExtra?: (ctx: { keys: string[]; rows: DbCell[][] }) => ReactNode;
  footer?: ReactNode;
};

export function GridSheet(props: GridSheetProps) {
  const {
    label,
    columns,
    rows,
    rowOffset = 0,
    totalRows,
    readOnly: readOnlyProp = true,
    editing,
    readOnlyNote,
    pendingBar,
    keyColumns = NO_KEYS,
    sort = [],
    onSort,
    selection,
    onSelectionChange,
    schema = "",
    table = "",
    bulkExtra,
    footer,
  } = props;
  const selectable = !!selection && !!onSelectionChange;
  const readOnly = readOnlyProp && !editing;

  const cols: ColInfo[] = useMemo(
    () =>
      columns.map((c) => ({
        name: c.name,
        type: c.type,
        numeric: isNumericType(c.type),
        key: keyColumns.includes(c.name),
      })),
    [columns, keyColumns],
  );
  const keyIdx = useMemo(() => cols.flatMap((c, i) => (c.key ? [i] : [])), [cols]);
  const keys = useMemo(
    () => editing?.rowKeys ?? rows.map((row, i) => rowKey(row, keyIdx, rowOffset + i)),
    [rows, keyIdx, rowOffset, editing?.rowKeys],
  );

  // Column widths: the type default, overridden by a resize.
  const [custom, setCustom] = useState<Record<string, number>>({});
  const widths = useMemo(
    () => cols.map((c, i) => custom[c.name] ?? defaultWidth(columns[i] as DbColumn, c.key)),
    [cols, columns, custom],
  );
  const gutter = (selectable ? 40 : 0) + 46;
  const tableW = gutter + widths.reduce((a, b) => a + b, 0);

  // Keyboard and range state.
  const [nav, setNav] = useState<NavState>({
    active: { r: rows.length ? 0 : -1, c: 0 },
    anchor: null,
  });
  const lastToggled = useRef<number | null>(null);
  const focusPending = useRef(false);
  const [note, setNote] = useState("");
  const [inspect, setInspect] = useState<number | null>(null);
  const [editAt, setEditAt] = useState<{ r: number; c: number } | null>(null);
  const scrollRef = useRef<HTMLDivElement>(null);
  const tableRef = useRef<HTMLTableElement>(null);

  // A new page or table: the position goes back to the start.
  const dataKey = `${schema}.${table}:${rowOffset}:${rows.length}:${cols.map((c) => c.name).join(",")}`;
  const lastKey = useRef(dataKey);
  if (lastKey.current !== dataKey) {
    lastKey.current = dataKey;
    lastToggled.current = null;
    setNav({ active: { r: rows.length ? 0 : -1, c: 0 }, anchor: null });
    setInspect(null);
    setEditAt(null);
  }

  const virt = useVirtualizer({
    count: rows.length,
    getScrollElement: () => scrollRef.current,
    estimateSize: () => ROW_H,
    overscan: OVERSCAN,
    scrollPaddingStart: HEAD_H,
    initialRect: { width: 1200, height: 640 },
  });
  const items = virt.getVirtualItems();
  const padTop = items.length ? (items[0]?.start ?? 0) : 0;
  const padBottom = items.length ? virt.getTotalSize() - (items[items.length - 1]?.end ?? 0) : 0;

  // Focus follows the active cell after a keyboard move, once its row is rendered.
  useLayoutEffect(() => {
    if (!focusPending.current) return;
    const { r, c } = nav.active;
    const el = tableRef.current?.querySelector<HTMLElement>(
      r < 0 ? `th[data-c="${c}"]` : `td[data-r="${r}"][data-c="${c}"]`,
    );
    if (el) {
      focusPending.current = false;
      el.focus();
    }
  });

  // The header checkbox: checked when every row is, mixed when some are.
  const allRef = useRef<HTMLInputElement>(null);
  const nSel = selection ? keys.filter((k) => selection.has(k)).length : 0;
  useEffect(() => {
    if (allRef.current) allRef.current.indeterminate = nSel > 0 && nSel < keys.length;
  }, [nSel, keys.length]);

  const rect: Rect | null = rectOf(nav);
  const dims: NavDims = {
    rows: rows.length,
    cols: cols.length,
    page: Math.max(1, Math.floor((virt.scrollRect?.height ?? 640) / ROW_H) - 2),
    readOnly,
  };

  const toggleRows = useCallback(
    (indexes: number[], on: boolean) => {
      if (!selection || !onSelectionChange) return;
      const next = new Set(selection);
      for (const i of indexes) {
        const k = keys[i];
        if (k === undefined) continue;
        if (on) next.add(k);
        else next.delete(k);
      }
      onSelectionChange(next);
      setNote(`${next.size} ${next.size === 1 ? "row" : "rows"} selected`);
    },
    [selection, onSelectionChange, keys],
  );

  const toggleOne = (r: number, shift: boolean) => {
    const k = keys[r];
    if (k === undefined || !selection) return;
    const on = !selection.has(k);
    toggleRows(shift ? rowSpan(lastToggled.current, r) : [r], on);
    lastToggled.current = r;
  };

  const copy = (q: Rect) => {
    void navigator.clipboard?.writeText(rectToTsv(rows, q)).then(
      () => setNote(`Copied ${rectCells(q)} ${rectCells(q) === 1 ? "cell" : "cells"} as TSV`),
      () => setNote("Couldn't copy to the clipboard"),
    );
  };

  const move = (to: NavState) => {
    setNav(to);
    focusPending.current = true;
    if (to.active.r >= 0) {
      const inView = items.some((it) => it.index === to.active.r);
      if (!inView) virt.scrollToIndex(to.active.r, { align: "auto" });
    }
  };

  const leading = editing?.leading ?? 0;

  // Why a cell can't be edited, or null. Primary-key cells are editable only in a new row.
  const reasonAt = (r: number, c: number): string | null => {
    const col = cols[c];
    const row = rows[r];
    if (!editing || !col || !row) return "This grid is read-only.";
    if (editing.marks[r]?.kind === "deleted") return "This row is marked for deletion.";
    return cellReadOnlyReason(
      { name: col.name, type: col.type },
      row[c],
      col.key && r >= leading ? [col.name] : [],
    );
  };

  const startEdit = (r: number, c: number) => {
    if (r < 0) return;
    const why = reasonAt(r, c);
    if (why) {
      setNote(why);
      return;
    }
    setNav({ active: { r, c }, anchor: null });
    setEditAt({ r, c });
  };

  const finishEdit = (r: number, c: number, d: EditDone) => {
    setEditAt(null);
    let to = { r, c };
    if (d.kind === "commit") {
      editing?.onCommit(r, c, d.value);
      const col = cols[c]?.name ?? "";
      setNote(d.value === null ? `${col} set to NULL` : `${col} changed`);
      if (d.move === "down") to = { r: r + 1, c };
      else if (d.move === "next") to = c + 1 < cols.length ? { r, c: c + 1 } : { r: r + 1, c: 0 };
      else if (d.move === "prev") to = c > 0 ? { r, c: c - 1 } : { r: r - 1, c: cols.length - 1 };
    }
    to = clampPos(to, { rows: rows.length, cols: cols.length });
    if (to.r < 0) to = { r, c };
    move({ active: to, anchor: null });
  };
  const finishRef = useRef(finishEdit);
  finishRef.current = finishEdit;
  const editApi: EditApi = useMemo(() => ({ finish: (r, c, d) => finishRef.current(r, c, d) }), []);

  const resize = (c: number, w: number) => {
    const col = cols[c];
    if (col) setCustom((m) => ({ ...m, [col.name]: clampWidth(w) }));
  };

  const onKeyDown = (e: React.KeyboardEvent<HTMLTableElement>) => {
    const t = e.target as HTMLElement;
    if (
      t.tagName === "INPUT" ||
      t.tagName === "BUTTON" ||
      t.tagName === "TEXTAREA" ||
      t.tagName === "SELECT"
    )
      return;
    // Alt+Left and Alt+Right on a header cell resize its column by 16 px.
    if (nav.active.r < 0 && e.altKey && (e.key === "ArrowLeft" || e.key === "ArrowRight")) {
      e.preventDefault();
      resize(nav.active.c, (widths[nav.active.c] ?? 0) + (e.key === "ArrowRight" ? 16 : -16));
      return;
    }
    const res = navigate(
      nav,
      { key: e.key, shift: e.shiftKey, ctrl: e.ctrlKey || e.metaKey },
      dims,
    );
    if (!res.handled) return;
    e.preventDefault();
    if (res.state !== nav) move(res.state);
    const { r, c } = res.state.active;
    if (res.action === "toggle-row") toggleOne(r, false);
    else if (res.action === "select-rows") toggleOne(r, true);
    else if (res.action === "copy") {
      const q = rectOf(res.state);
      if (q) copy(q);
    } else if (res.action === "inspect") setInspect(r);
    else if (res.action === "edit") startEdit(r, c);
    else if (res.action === "sort") {
      const col = cols[c];
      if (col) onSort?.(col.name, e.shiftKey);
    }
  };

  // Mouse: click a cell, drag or Shift+click for a range, click a gutter number for a row.
  const dragging = useRef(false);
  useEffect(() => {
    const up = () => {
      dragging.current = false;
    };
    window.addEventListener("mouseup", up);
    return () => window.removeEventListener("mouseup", up);
  }, []);

  const onMouseDown = (e: React.MouseEvent<HTMLTableElement>) => {
    if (e.button !== 0) return;
    const t = e.target as HTMLElement;
    if (t.closest(".rz") || t.closest(".cb") || t.closest("th")) return;
    const rn = t.closest<HTMLElement>("td[data-rn]");
    if (rn) {
      const r = Number(rn.dataset.rn);
      e.preventDefault();
      setNav({ active: { r, c: cols.length - 1 }, anchor: { r, c: 0 } });
      tableRef.current?.querySelector<HTMLElement>(`td[data-r="${r}"][data-c="0"]`)?.focus();
      return;
    }
    const td = t.closest<HTMLElement>("td[data-c]");
    if (!td) return;
    const pos = { r: Number(td.dataset.r), c: Number(td.dataset.c) };
    dragging.current = true;
    setNav((s) =>
      e.shiftKey && s.active.r >= 0
        ? { active: pos, anchor: s.anchor ?? s.active }
        : { active: pos, anchor: null },
    );
  };
  const onMouseOver = (e: React.MouseEvent<HTMLTableElement>) => {
    if (!dragging.current) return;
    const td = (e.target as HTMLElement).closest<HTMLElement>("td[data-c]");
    if (!td) return;
    const pos = { r: Number(td.dataset.r), c: Number(td.dataset.c) };
    setNav((s) =>
      s.active.r === pos.r && s.active.c === pos.c
        ? s
        : { active: pos, anchor: s.anchor ?? s.active },
    );
  };
  const onClick = (e: React.MouseEvent<HTMLTableElement>) => {
    const t = e.target as HTMLElement;
    const cb = t.closest<HTMLInputElement>("input.cb");
    if (cb) {
      if (cb.id === "gs-all") {
        const all = rows.map((_, i) => i);
        toggleRows(all, nSel < keys.length);
      } else toggleOne(Number(cb.dataset.r), e.shiftKey);
      return;
    }
    const btn = t.closest<HTMLElement>("button[data-sort]");
    if (btn) {
      const name = btn.dataset.sort ?? "";
      const c = cols.findIndex((x) => x.name === name);
      if (c >= 0) setNav({ active: { r: -1, c }, anchor: null });
      onSort?.(name, e.shiftKey);
    }
  };
  const onDoubleClick = (e: React.MouseEvent<HTMLTableElement>) => {
    const rn = (e.target as HTMLElement).closest<HTMLElement>("td[data-rn]");
    if (rn) {
      setInspect(Number(rn.dataset.rn));
      return;
    }
    const td = (e.target as HTMLElement).closest<HTMLElement>("td[data-c]");
    if (td && editing) startEdit(Number(td.dataset.r), Number(td.dataset.c));
  };

  // Column resize by the mouse: the <col> and the table width change directly while dragging,
  // and the width is committed once, on release.
  const startResize = (e: React.PointerEvent<HTMLElement>, c: number) => {
    if (e.button !== 0) return;
    e.preventDefault();
    e.stopPropagation();
    const start = e.clientX;
    const w0 = widths[c] ?? 0;
    const colEl = tableRef.current?.querySelectorAll("colgroup col")[c + (selectable ? 2 : 1)] as
      | HTMLElement
      | undefined;
    const tbl = tableRef.current;
    const handle = e.currentTarget;
    handle.setPointerCapture(e.pointerId);
    handle.classList.add("drag");
    const on = (ev: PointerEvent) => {
      const w = clampWidth(w0 + ev.clientX - start);
      if (colEl) colEl.style.width = `${w}px`;
      if (tbl) tbl.style.width = `${tableW - w0 + w}px`;
    };
    const off = (ev: PointerEvent) => {
      handle.removeEventListener("pointermove", on);
      handle.removeEventListener("pointerup", off);
      handle.removeEventListener("pointercancel", off);
      handle.classList.remove("drag");
      resize(c, w0 + ev.clientX - start);
    };
    handle.addEventListener("pointermove", on);
    handle.addEventListener("pointerup", off);
    handle.addEventListener("pointercancel", off);
  };

  // Edge shadows for horizontal scroll, written straight to the class list (no re-render).
  const wrapRef = useRef<HTMLDivElement>(null);
  const edges = useCallback(() => {
    const s = scrollRef.current;
    const w = wrapRef.current;
    if (!s || !w) return;
    w.classList.toggle("scrolled", s.scrollLeft > 2);
    w.classList.toggle("more-r", s.scrollLeft + s.clientWidth < s.scrollWidth - 2);
  }, []);
  useEffect(edges);

  const selectedRows = useMemo(
    () => (selection ? rows.filter((_, i) => selection.has(keys[i] ?? "")) : []),
    [rows, keys, selection],
  );
  const selectedKeys = useMemo(
    () => (selection ? keys.filter((k) => selection.has(k)) : []),
    [keys, selection],
  );
  const exportCsv = () => {
    download(csvFileName(schema || "rows", table || "export"), toCsv(columns, selectedRows));
    setNote(`Exported ${selectedRows.length} rows as CSV`);
  };
  const clearSel = () => {
    onSelectionChange?.(new Set());
    lastToggled.current = null;
    setNote("Selection cleared");
  };

  const stats = rect ? rectStats(rows, columns, rect) : null;
  const statLeft = rect
    ? `${cols[rect.c1]?.name ?? ""}${rect.c1 !== rect.c2 ? ` … ${cols[rect.c2]?.name ?? ""}` : ""} · row ${formatCount(rowOffset + rect.r1 - leading + 1)}${rect.r1 !== rect.r2 ? `–${formatCount(rowOffset + rect.r2 - leading + 1)}` : ""}`
    : `${formatCount(rows.length - leading)} row${rows.length - leading === 1 ? "" : "s"} loaded`;
  const statRight =
    stats && rect
      ? `count ${formatCount(stats.count)}${stats.numeric > 1 ? ` · sum ${formatCount(Math.round(stats.sum * 100) / 100)} · avg ${formatCount(Math.round(stats.avg * 100) / 100)}` : ""}`
      : editing
        ? "double-click or Enter edits · Esc cancels · Ctrl+C copies TSV"
        : `${readOnlyNote ?? "read-only"} · drag to select · Ctrl+C copies TSV`;

  const inspectRow = inspect !== null ? rows[inspect] : undefined;
  const rowCount = (totalRows ?? -1) >= 0 ? (totalRows as number) + 1 : -1;

  return (
    <section
      className={cx("gs", "tb-card", !selectable && "nosel", selectedKeys.length > 0 && "has-bulk")}
      aria-label={label}
    >
      <div className="gs-grid" ref={wrapRef}>
        <div className="gs-scroll" ref={scrollRef} onScroll={edges}>
          {/* biome-ignore lint/a11y/useKeyWithMouseEvents: the mouse drag only adds to the keyboard model */}
          <table
            ref={(el) => {
              tableRef.current = el;
              if (el) el.style.width = `${tableW}px`;
            }}
            className="sx"
            // biome-ignore lint/a11y/noNoninteractiveElementToInteractiveRole: a data grid
            role="grid"
            aria-label={label}
            aria-rowcount={rowCount}
            aria-colcount={cols.length + (selectable ? 2 : 1)}
            aria-readonly={readOnly ? true : undefined}
            aria-multiselectable={selectable ? true : undefined}
            onKeyDown={onKeyDown}
            onMouseDown={onMouseDown}
            onMouseOver={onMouseOver}
            onClick={onClick}
            onDoubleClick={onDoubleClick}
          >
            <colgroup>
              {selectable && <col ref={setWidth(40)} />}
              <col ref={setWidth(46)} />
              {widths.map((w, i) => (
                <col key={cols[i]?.name} ref={setWidth(w)} />
              ))}
            </colgroup>
            <thead>
              <tr aria-rowindex={1}>
                {selectable && (
                  <th className="ckc" scope="col">
                    <input
                      ref={allRef}
                      id="gs-all"
                      type="checkbox"
                      className="cb"
                      tabIndex={-1}
                      checked={keys.length > 0 && nSel === keys.length}
                      onChange={() => {}}
                      aria-label="Select all rows on this page"
                    />
                  </th>
                )}
                <th className="rn" scope="col">
                  <span className="gs-sr">Row number</span>
                </th>
                {cols.map((col, c) => {
                  const dir = sortDirOf(sort, col.name);
                  const order = sort.findIndex((s) => s.column === col.name);
                  const active = nav.active.r === -1 && nav.active.c === c;
                  const hl = rect !== null && c >= rect.c1 && c <= rect.c2;
                  return (
                    <th
                      key={col.name}
                      scope="col"
                      data-r={-1}
                      data-c={c}
                      tabIndex={active ? 0 : -1}
                      aria-sort={dir ? (dir === "asc" ? "ascending" : "descending") : undefined}
                      className={cx(
                        "sortable",
                        c === 0 && "frz",
                        col.numeric && "r",
                        dir,
                        hl && "hl",
                      )}
                    >
                      <button type="button" className="th" data-sort={col.name} tabIndex={-1}>
                        <span className="nm">
                          {col.key && (
                            <span className="pk" title="primary key">
                              <IconKey {...ico} />
                            </span>
                          )}
                          <span className="t">{col.name}</span>
                          <IconArrowDown {...ico} className="ico srt" />
                          {dir && sort.length > 1 && <span className="ord">{order + 1}</span>}
                        </span>
                        <span className="ty">{col.type}</span>
                      </button>
                      <hr
                        className="rz"
                        aria-orientation="vertical"
                        aria-label={`Resize ${col.name}`}
                        aria-valuenow={widths[c]}
                        aria-valuemin={64}
                        aria-valuemax={640}
                        onPointerDown={(e) => startResize(e, c)}
                      />
                    </th>
                  );
                })}
              </tr>
            </thead>
            <tbody>
              {padTop > 0 && (
                <tr className="gs-pad">
                  <td colSpan={cols.length + (selectable ? 2 : 1)} ref={setHeight(padTop)} />
                </tr>
              )}
              {items.map((it) => {
                const row = rows[it.index];
                if (!row) return null;
                const r = it.index;
                const inRect = rect !== null && r >= rect.r1 && r <= rect.r2;
                const k = keys[r] ?? "";
                return (
                  <GridRow
                    key={k}
                    row={row}
                    r={r}
                    abs={rowOffset + r - leading + 1}
                    cols={cols}
                    checked={selection?.has(k) ?? false}
                    selectable={selectable}
                    activeC={nav.active.r === r ? nav.active.c : -1}
                    c1={inRect && rect ? rect.c1 : -1}
                    c2={inRect && rect ? rect.c2 : -1}
                    inRange={inRect}
                    mark={editing?.marks[r] ?? NO_MARK}
                    editC={editAt?.r === r ? editAt.c : -1}
                    ed={editing ? editApi : null}
                    newRow={r < leading}
                    lockedRow={editing?.marks[r]?.kind === "deleted"}
                    allowKey={r < leading}
                    rowLabel={
                      r < leading ? `new row ${r + 1}` : `row ${rowOffset + r - leading + 1}`
                    }
                  />
                );
              })}
              {padBottom > 0 && (
                <tr className="gs-pad">
                  <td colSpan={cols.length + (selectable ? 2 : 1)} ref={setHeight(padBottom)} />
                </tr>
              )}
            </tbody>
          </table>
        </div>
      </div>
      <div className="stat">
        <span>{statLeft}</span>
        <span className="num">{statRight}</span>
      </div>
      {pendingBar}
      {footer}
      {selectable && (
        <div
          className={cx("bulk", selectedKeys.length > 0 && "show")}
          role="toolbar"
          aria-label="Bulk actions"
          inert={selectedKeys.length === 0}
        >
          <b className="num">{formatCount(selectedKeys.length)} selected</b>
          <Btn size="sm" icon={<IconDownload {...ico} />} onClick={exportCsv}>
            Export CSV
          </Btn>
          {bulkExtra?.({ keys: selectedKeys, rows: selectedRows })}
          <Btn
            kind="ghost"
            size="sm"
            icon={<IconX {...ico} />}
            aria-label="Clear selection"
            onClick={clearSel}
          />
        </div>
      )}
      <div className="gs-sr" role="status" aria-live="polite">
        {note}
      </div>
      <Modal
        open={inspect !== null && !!inspectRow}
        onOpenChange={(o) => {
          if (!o) {
            setInspect(null);
            focusPending.current = true;
          }
        }}
        title={`Row ${formatCount(rowOffset + (inspect ?? 0) - leading + 1)}`}
        description={schema && table ? `${schema}.${table}` : undefined}
        wide
        footer={<Btn onClick={() => setInspect(null)}>Close</Btn>}
      >
        <dl className="gs-insp">
          {cols.map((col, i) => {
            const v = cellView(inspectRow?.[i]);
            return (
              <div key={col.name}>
                <dt>
                  {col.name} <span className="faint">{col.type}</span>
                </dt>
                <dd>{v.kind === "null" ? <span className="null">NULL</span> : v.full}</dd>
              </div>
            );
          })}
        </dl>
      </Modal>
    </section>
  );
}
