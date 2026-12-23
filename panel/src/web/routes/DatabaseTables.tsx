import type { DbCell, DbFilter, DbResultBody, DbSchemaTable } from "@shared/contracts";
import { previewBatch } from "@shared/editSql";
import {
  IconArrowLeft,
  IconArrowRight,
  IconCopy,
  IconFilter,
  IconPlus,
  IconRefresh,
  IconStack2,
  IconTerminal2,
  IconTrash,
  IconX,
} from "@tabler/icons-react";
import { type ReactNode, useCallback, useEffect, useMemo, useRef, useState } from "react";
import { Modal } from "../components/Dialog";
import { GridSheet, NO_MARK, type RowMark } from "../components/GridSheet";
import { PendingBar, ReviewDialog } from "../components/PendingEdits";
import { ColumnsMenu, QueryBar, ViewsMenu } from "../components/QueryBar";
import { Select } from "../components/Select";
import { TableRail, type TableRef } from "../components/TableRail";
import { useToast } from "../components/Toast";
import { Banner, Btn, Empty, ico, Skeleton } from "../components/ui";
import { buildSelectSql, putConsoleSql } from "../lib/consoleSql";
import { dbErrorMessage, formatCount, type RunState, useDbRun } from "../lib/dbRequest";
import {
  type ApplyFailure,
  addInsert,
  cellValue,
  changeCount,
  describeFailure,
  editCell,
  editNewCell,
  emptyPending,
  isEmpty,
  keyOf,
  overCap,
  type Pending,
  removeInsert,
  rowCount,
  summary,
  toEdits,
  toggleDelete,
} from "../lib/editModel";
import { rowKey, tableEditability } from "../lib/gridModel";
import {
  countRequest,
  DEFAULT_PAGE_SIZE,
  PAGE_SIZES,
  type PageSize,
  pruneToColumns,
  rowsRequest,
  type SortKey,
  toggleSort,
} from "../lib/queryModel";
import {
  type ColumnPrefs,
  loadPrefs,
  loadViews,
  NO_PREFS,
  prefsKey,
  type SavedView,
  savePrefs,
  saveViews,
  upsertView,
  viewsKey,
  visibleColumns,
} from "../lib/tablePrefs";

// Tables: the table browser and, for roles that can write, a spreadsheet-style editor. A rail of
// tables, a query bar of filter and sort chips, and a windowed grid. Reading maps onto pg.schema,
// pg.rows and pg.count. Editing keeps its changes pending in React state (keyed by primary key);
// Apply sends them as structured edits (op pg.batch) that the API turns into parameterised
// statements and the agent runs as one transaction. The result lives in React state only and is
// dropped on unmount.

const NO_PK: readonly string[] = [];

export { groupBySchema } from "../components/TableRail";

// The text of a failed or refused answer, for a banner. A database error is
// user data and may be shown here because it came inside the encrypted body.
export function failureText(state: RunState): string | null {
  if (state.phase === "failed") return dbErrorMessage(state.error);
  if (state.phase === "done" && state.result.error) return state.result.error.message;
  return null;
}

const KEYWORDS =
  /\b(SELECT|FROM|WHERE|AND|ORDER BY|LIMIT|ILIKE|IS NOT NULL|IS NULL|NULLS LAST|ASC|DESC|IN)\b/;

// SQL as text nodes with the keywords wrapped, never as HTML.
function SqlText({ sql }: { sql: string }) {
  let at = 0;
  return (
    <>
      {sql.split(KEYWORDS).map((part, i) => {
        const key = at;
        at += part.length + 1;
        return i % 2 === 1 ? (
          <span key={key} className="kw">
            {part}
          </span>
        ) : (
          part
        );
      })}
    </>
  );
}

// Which of the page's columns to show, with each row cut down to match.
function project(
  all: { name: string; type: string }[],
  rows: DbCell[][],
  prefs: ColumnPrefs,
): { columns: { name: string; type: string }[]; rows: DbCell[][] } {
  const shown = visibleColumns(all, prefs);
  if (shown.length === all.length && shown.every((c, i) => c === all[i])) {
    return { columns: all, rows };
  }
  const idx = shown.map((c) => all.indexOf(c));
  return { columns: shown, rows: rows.map((r) => idx.map((i) => r[i] ?? {})) };
}

// Full bleed: while this page is mounted the shell's page frame is pinned between
// the navbar and the bottom edge (db-browser.css, body.tables-full), so the rail and the grid
// fill the screen and only the grid scrolls. The sidebar folds on its own (Sidebars.tsx).
function useFullBleed() {
  useEffect(() => {
    document.body.classList.add("tables-full");
    return () => document.body.classList.remove("tables-full");
  }, []);
}

export function DatabaseTables({
  slug,
  db,
  onOpenConsole,
  extraActs,
  canWrite = false,
  guard = false,
}: {
  slug: string;
  db: string;
  // The role can write (database.write). The API and the agent check it again.
  canWrite?: boolean;
  // The database is over its disk quota: writes are refused.
  guard?: boolean;
  // Called after the SQL has been put in sessionStorage; the host opens the console.
  onOpenConsole?: () => void;
  // More buttons for the page header (the Download SQL dump button).
  extraActs?: ReactNode;
}) {
  useFullBleed();
  const schemaRun = useDbRun(slug, db);
  const rowsRun = useDbRun(slug, db);
  const countRun = useDbRun(slug, db);
  const applyRun = useDbRun(slug, db); // its own instance: paging never cancels a running Apply
  const toast = useToast();
  const scope = `${slug}/${db}`;

  const [selected, setSelected] = useState<TableRef | null>(null);
  const [filters, setFilters] = useState<DbFilter[]>([]);
  const [sorts, setSorts] = useState<SortKey[]>([]);
  const [page, setPage] = useState(0);
  const [pageSize, setPageSize] = useState<PageSize>(DEFAULT_PAGE_SIZE);
  const [prefs, setPrefs] = useState<ColumnPrefs>(NO_PREFS);
  const [views, setViews] = useState<SavedView[]>([]);
  const [viewName, setViewName] = useState<string | null>(null);
  const [selection, setSelection] = useState<Set<string>>(new Set());
  const [consoleSql, setConsoleSql] = useState<string | null>(null);
  const [pending, setPending] = useState<Pending>(emptyPending);
  const [review, setReview] = useState(false);
  const [failure, setFailure] = useState<ApplyFailure | null>(null);
  const [switchTo, setSwitchTo] = useState<TableRef | null>(null);

  const loadSchema = schemaRun.run;
  useEffect(() => {
    void loadSchema("read", { op: "pg.schema" });
  }, [loadSchema]);

  const tables: DbSchemaTable[] = useMemo(
    () => (schemaRun.state.phase === "done" ? (schemaRun.state.result.schema ?? []) : []),
    [schemaRun.state],
  );
  const table =
    tables.find((t) => t.schema === selected?.schema && t.name === selected?.name) ?? null;

  // Switching table: its own saved views and column settings, a clean query.
  const choose = useCallback(
    (t: TableRef) => {
      setSelected({ schema: t.schema, name: t.name });
      setFilters([]);
      setSorts([]);
      setPage(0);
      setViewName(null);
      setSelection(new Set());
      setPending(emptyPending());
      setFailure(null);
      setReview(false);
      setPrefs(loadPrefs(localStorage, prefsKey(scope, t.schema, t.name)));
      setViews(loadViews(localStorage, viewsKey(scope, t.schema, t.name)));
    },
    [scope],
  );

  // Pick the first table once the schema arrives.
  useEffect(() => {
    if (!selected && tables.length > 0) {
      const t = tables.find((x) => x.schema === "public") ?? tables[0];
      if (t) choose(t);
    }
  }, [selected, tables, choose]);

  const runRows = rowsRun.run;
  const runCount = countRun.run;
  const resetCount = countRun.reset;
  const load = useCallback(() => {
    if (!selected) return;
    void runRows(
      "read",
      rowsRequest(
        { schema: selected.schema, table: selected.name },
        filters,
        sorts,
        page,
        pageSize,
      ),
    );
  }, [selected, filters, sorts, page, pageSize, runRows]);
  useEffect(load, [load]);

  useEffect(() => {
    if (!selected || filters.length === 0) {
      resetCount();
      return;
    }
    void runCount("read", countRequest({ schema: selected.schema, table: selected.name }, filters));
  }, [selected, filters, runCount, resetCount]);

  const qualified = selected ? `${selected.schema}.${selected.name}` : "";

  // Keep the last answer for this table on screen while the next one loads.
  const last = useRef<{ q: string; result: DbResultBody } | null>(null);
  if (rowsRun.state.phase === "done" && !rowsRun.state.result.error) {
    last.current = { q: qualified, result: rowsRun.state.result };
  }
  const fresh = rowsRun.state.phase === "done" ? rowsRun.state.result : null;
  const result: DbResultBody | null =
    fresh ?? (last.current?.q === qualified ? last.current.result : null);
  useEffect(() => {
    if (rowsRun.state.phase === "done") setSelection(new Set());
  }, [rowsRun.state]);

  const allColumns = useMemo(() => result?.columns ?? table?.columns ?? [], [result, table]);
  // ---- editing: the rows as loaded, the pending edits merged on top, and the marks ----------
  const pk = table?.primary_key ?? NO_PK;
  const editab = tableEditability(table, allColumns);
  const writeOff = !canWrite
    ? "Editing needs the admin role."
    : guard
      ? "Writes are blocked: this database is over its disk quota."
      : null;
  const editable = editab.editable && writeOff === null;
  const whyReadOnly = editab.editable ? writeOff : (editab.reason ?? null);
  const applying = applyRun.state.phase === "running";
  const baseRows = result?.rows ?? [];
  const keyIdx = useMemo(
    () => allColumns.flatMap((c, i) => (pk.includes(c.name) ? [i] : [])),
    [allColumns, pk],
  );
  const baseKeys = useMemo(
    () => baseRows.map((r, i) => rowKey(r, keyIdx, page * pageSize + i)),
    [baseRows, keyIdx, page, pageSize],
  );
  const typeOf = useCallback(
    (name: string) => allColumns.find((c) => c.name === name)?.type ?? "",
    [allColumns],
  );
  const failedStatement = failure?.statement ?? null;
  const grid = useMemo(() => {
    const ups = new Map(pending.updates.map((u) => [u.rk, u]));
    const dels = new Set(pending.deletes.map((d) => d.rk));
    const newRows: DbCell[][] = pending.inserts.map((ins) =>
      allColumns.map((col) => {
        const v = ins.values[col.name];
        return v === undefined ? { v: "" } : v === null ? {} : { v };
      }),
    );
    const merged = baseRows.map((row, i) => {
      const u = ups.get(baseKeys[i] ?? "");
      if (!u) return row;
      return row.map((cell, c) => {
        const ch = u.changes[allColumns[c]?.name ?? ""];
        return ch ? (ch.value === null ? {} : { v: ch.value }) : cell;
      });
    });
    const proj = project(allColumns, [...newRows, ...merged], prefs);
    const names = proj.columns.map((c) => c.name);
    let failedRk: string | null = null;
    let failedId: number | null = null;
    if (failedStatement !== null) {
      const nu = pending.updates.length;
      const ni = pending.inserts.length;
      if (failedStatement < nu) failedRk = pending.updates[failedStatement]?.rk ?? null;
      else if (failedStatement < nu + ni)
        failedId = pending.inserts[failedStatement - nu]?.id ?? null;
      else failedRk = pending.deletes[failedStatement - nu - ni]?.rk ?? null;
    }
    const marks: RowMark[] = [
      ...pending.inserts.map(
        (ins): RowMark => ({
          kind: "new",
          edited: [],
          failed: ins.id === failedId,
        }),
      ),
      ...baseKeys.map((k): RowMark => {
        const u = ups.get(k);
        const deleted = dels.has(k);
        const failed = k === failedRk;
        if (!u && !deleted && !failed) return NO_MARK;
        return {
          kind: deleted ? "deleted" : undefined,
          edited: u
            ? Object.keys(u.changes).flatMap((n) => (names.includes(n) ? [names.indexOf(n)] : []))
            : [],
          failed,
        };
      }),
    ];
    const rowKeys = [...pending.inserts.map((i) => `+${i.id}`), ...baseKeys];
    return { view: proj, marks, rowKeys, leading: newRows.length };
  }, [pending, allColumns, baseRows, baseKeys, prefs, failedStatement]);
  const view = grid.view;

  const onCommit = (r: number, c: number, value: string | null) => {
    const col = view.columns[c];
    if (!col) return;
    if (r < grid.leading) {
      const ins = pending.inserts[r];
      // An untouched cell of a new row shows empty and keeps its default; Enter on it changes nothing.
      if (!ins || (value === "" && ins.values[col.name] === undefined)) return;
      setPending((p) => editNewCell(p, ins.id, col.name, value));
      return;
    }
    const i = r - grid.leading;
    const row = baseRows[i];
    const ci = allColumns.findIndex((x) => x.name === col.name);
    const key = row ? keyOf(row, allColumns, pk) : null;
    if (!row || !key || ci < 0) return;
    const rk = baseKeys[i] ?? "";
    setPending((p) => editCell(p, { rk, key }, col.name, cellValue(row[ci]), value));
    setFailure(null);
  };

  const duplicate = (keys: string[]) => {
    setPending((p) => {
      let n = p;
      for (const k of keys) {
        const row = baseRows[baseKeys.indexOf(k)];
        if (!row) continue;
        const values: Record<string, string | null> = {};
        allColumns.forEach((col, ci) => {
          const cell = row[ci];
          if (cell?.t || cell?.b) return; // cut or binary values can't be copied
          values[col.name] = cellValue(cell);
        });
        n = addInsert(n, values);
      }
      return n;
    });
    setSelection(new Set());
  };
  const markDeleted = (keys: string[]) => {
    setPending((p) => {
      let n = p;
      for (const k of keys) {
        if (k.startsWith("+")) {
          n = removeInsert(n, Number(k.slice(1)));
          continue;
        }
        const i = baseKeys.indexOf(k);
        const key = baseRows[i] ? keyOf(baseRows[i], allColumns, pk) : null;
        if (key) n = toggleDelete(n, { rk: k, key });
      }
      return n;
    });
    setSelection(new Set());
    setFailure(null);
  };

  const edits = useMemo(() => toEdits(pending, typeOf), [pending, typeOf]);
  const meta = useMemo(
    () => ({
      schema: selected?.schema ?? "",
      table: selected?.name ?? "",
      primaryKey: [...pk],
      columns: allColumns.map((c) => c.name),
      kind: table?.kind,
    }),
    [selected, pk, allColumns, table],
  );
  const statements = useMemo(() => {
    if (!review) return [];
    try {
      return previewBatch(meta, edits.edits);
    } catch (e) {
      return [e instanceof Error ? e.message : "These edits can't be applied."];
    }
  }, [review, meta, edits]);

  const apply = async () => {
    if (!selected || !table) return;
    setFailure(null);
    const res = await applyRun.run("write", {
      op: "pg.batch",
      schema: selected.schema,
      table: selected.name,
      primaryKey: [...pk],
      edits: edits.edits,
      confirm: "simple",
    });
    if (!res) return; // the failure is in applyRun.state
    const f = describeFailure(res, edits.labels);
    if (f) {
      setFailure(f);
      return;
    }
    const n = changeCount(pending);
    setPending(emptyPending());
    setReview(false);
    toast(`Applied ${n} ${n === 1 ? "change" : "changes"}`);
    load();
  };
  const applyError =
    failure?.message ??
    (applyRun.state.phase === "failed" ? dbErrorMessage(applyRun.state.error) : null);

  const changeFilters = (f: DbFilter[]) => {
    setFilters(f);
    setPage(0);
    setViewName(null);
  };
  const changeSorts = (s: SortKey[]) => {
    setSorts(s);
    setPage(0);
    setViewName(null);
  };
  const changePrefs = (p: ColumnPrefs) => {
    setPrefs(p);
    setViewName(null);
    if (selected) savePrefs(localStorage, prefsKey(scope, selected.schema, selected.name), p);
  };
  const changeViews = (v: SavedView[]) => {
    setViews(v);
    if (selected) saveViews(localStorage, viewsKey(scope, selected.schema, selected.name), v);
  };
  const applyView = (v: SavedView) => {
    const names = allColumns.map((c) => c.name);
    setFilters(pruneToColumns(v.filters, names));
    setSorts(pruneToColumns(v.sort, names));
    const p = { hidden: v.hidden, order: v.order ?? [] };
    setPrefs(p);
    if (selected) savePrefs(localStorage, prefsKey(scope, selected.schema, selected.name), p);
    if (v.pageSize) setPageSize(v.pageSize as PageSize);
    setPage(0);
    setViewName(v.name);
  };
  const saveView = (name: string) => {
    changeViews(
      upsertView(views, {
        name,
        // The chips are built by makeFilter, which only makes the 11 known operators.
        filters: filters as SavedView["filters"],
        sort: sorts,
        hidden: prefs.hidden,
        order: prefs.order,
        pageSize,
      }),
    );
    setViewName(name);
  };

  const openConsole = () => {
    if (!selected) return;
    const shown = visibleColumns(allColumns, prefs);
    setConsoleSql(
      buildSelectSql({
        schema: selected.schema,
        table: selected.name,
        filters,
        sort: sorts,
        columns: shown.length === allColumns.length ? null : shown.map((c) => c.name),
        limit: pageSize,
      }),
    );
  };

  if (
    schemaRun.state.phase === "failed" ||
    (schemaRun.state.phase === "done" && schemaRun.state.result.error)
  ) {
    return (
      <Banner
        tone="bad"
        acts={
          <Btn
            size="sm"
            icon={<IconRefresh {...ico} />}
            onClick={() => loadSchema("read", { op: "pg.schema" })}
          >
            Retry
          </Btn>
        }
      >
        <b>Couldn't read the tables.</b> {failureText(schemaRun.state)}
      </Banner>
    );
  }

  if (schemaRun.state.phase === "done" && tables.length === 0) {
    return (
      <Empty icon={<IconStack2 {...ico} className="ico lg" />} title="No tables yet">
        This database has no tables. Create some from your app's migrations or the SQL console.
      </Empty>
    );
  }

  const rowsError = failureText(rowsRun.state);
  const matchCount =
    countRun.state.phase === "done" && !countRun.state.result.error
      ? (countRun.state.result.row_count ?? null)
      : null;
  const shown = result?.rows?.length ?? 0;
  const from = page * pageSize + 1;
  const estimate = table?.rows;
  const rawTotal = filters.length > 0 ? matchCount : (estimate ?? null);
  // An estimate can be stale (0 for a view or a table never analysed): don't show one
  // that is smaller than what is already on screen.
  const total = rawTotal !== null && rawTotal >= from + shown - 1 && rawTotal > 0 ? rawTotal : null;
  // The agent sets `truncated` on a page when another page follows it.
  const hasNext = result?.truncated === true;
  const busy = rowsRun.state.phase === "running" || applying;

  const pager = (
    <div className="stat pg">
      <span className="num">
        {shown === 0
          ? "No more rows"
          : `Rows ${formatCount(from)}–${formatCount(from + shown - 1)}${
              total !== null ? ` of ${filters.length > 0 ? "" : "~"}${formatCount(total)}` : ""
            }`}
      </span>
      <span className="pg-acts">
        <span>Rows per page</span>
        <span className="pg-size">
          <Select
            label="Rows per page"
            value={String(pageSize)}
            options={PAGE_SIZES.map((n) => ({ value: String(n), label: String(n) }))}
            onValueChange={(v) => {
              setPage(0);
              setPageSize(Number(v) as PageSize);
            }}
          />
        </span>
        <Btn
          size="sm"
          icon={<IconArrowLeft {...ico} />}
          aria-label="Previous page"
          disabled={page === 0 || busy}
          onClick={() => setPage((p) => Math.max(0, p - 1))}
        />
        <Btn
          size="sm"
          icon={<IconArrowRight {...ico} />}
          aria-label="Next page"
          disabled={!hasNext || busy}
          onClick={() => setPage((p) => p + 1)}
        />
      </span>
    </div>
  );

  let main: ReactNode;
  if (!selected || schemaRun.state.phase === "running") {
    main = <Skeleton w="100%" h={180} />;
  } else if (rowsError) {
    main = (
      <Banner
        tone="bad"
        acts={
          <Btn size="sm" icon={<IconRefresh {...ico} />} onClick={load}>
            Retry
          </Btn>
        }
      >
        <b>Couldn't read this table.</b> {rowsError}
      </Banner>
    );
  } else if (!result) {
    main = <Skeleton w="100%" h={180} />;
  } else if (view.rows.length === 0 && page === 0 && filters.length > 0) {
    main = (
      <Empty
        icon={<IconFilter {...ico} className="ico lg" />}
        title="No rows match"
        action={
          <Btn icon={<IconX {...ico} />} onClick={() => changeFilters([])}>
            Clear filters
          </Btn>
        }
      >
        Nothing in {qualified} matches those filters.
      </Empty>
    );
  } else if (view.rows.length === 0 && page === 0) {
    main = (
      <Empty
        icon={<IconStack2 {...ico} className="ico lg" />}
        title="This table is empty"
        action={
          editable ? (
            <Btn icon={<IconPlus {...ico} />} onClick={() => setPending((p) => addInsert(p))}>
              Add a row
            </Btn>
          ) : undefined
        }
      >
        {qualified} has no rows yet.
        {table && table.columns.length > 0 && (
          <> The columns are still there: {table.columns.map((c) => c.name).join(", ")}.</>
        )}
      </Empty>
    );
  } else {
    main = (
      <div className={busy ? "gs-wrap busy" : "gs-wrap"} aria-busy={busy}>
        <GridSheet
          key={qualified}
          label={`Rows of ${qualified}`}
          columns={view.columns}
          rows={view.rows}
          editing={
            editable
              ? { marks: grid.marks, leading: grid.leading, rowKeys: grid.rowKeys, onCommit }
              : undefined
          }
          readOnlyNote={whyReadOnly ?? undefined}
          pendingBar={
            <PendingBar
              changes={changeCount(pending)}
              rows={rowCount(pending)}
              busy={applying}
              onDiscard={() => {
                setPending(emptyPending());
                setFailure(null);
              }}
              onReview={() => {
                applyRun.reset();
                setFailure(null);
                setReview(true);
              }}
            />
          }
          bulkExtra={
            editable
              ? ({ keys }) => (
                  <>
                    <Btn
                      size="sm"
                      icon={<IconCopy {...ico} />}
                      title="Add copies of these rows as new rows you can edit"
                      onClick={() => duplicate(keys)}
                    >
                      Duplicate
                    </Btn>
                    <Btn
                      size="sm"
                      icon={<IconTrash {...ico} />}
                      title="Mark these rows for deletion; nothing is deleted until you apply"
                      onClick={() => markDeleted(keys)}
                    >
                      Delete
                    </Btn>
                  </>
                )
              : undefined
          }
          rowOffset={page * pageSize}
          totalRows={total}
          keyColumns={table?.primary_key}
          sort={sorts}
          onSort={(column, additive) => changeSorts(toggleSort(sorts, column, additive))}
          selection={selection}
          onSelectionChange={setSelection}
          schema={selected.schema}
          table={selected.name}
          footer={pager}
        />
      </div>
    );
  }

  return (
    <div className="tbx">
      <TableRail
        tables={tables}
        selected={selected}
        loading={schemaRun.state.phase !== "done"}
        onPick={(t) => {
          if (selected?.schema === t.schema && selected.name === t.name) return;
          if (!isEmpty(pending)) setSwitchTo(t);
          else choose(t);
        }}
      />
      <div className="m6">
        {selected && (
          <div className="phead">
            <div>
              <h1 className="mono">{qualified}</h1>
              <div className="sub">
                {db} ·{" "}
                {table
                  ? `${table.rows !== undefined ? `~${formatCount(table.rows)} rows · ` : ""}${table.columns.length} columns`
                  : ""}
              </div>
            </div>
            <div className="acts">
              <ViewsMenu
                views={views}
                current={viewName}
                onApply={applyView}
                onSave={saveView}
                onDelete={(n) => {
                  changeViews(views.filter((v) => v.name !== n));
                  if (viewName === n) setViewName(null);
                }}
              />
              <ColumnsMenu columns={allColumns} prefs={prefs} onChange={changePrefs} />
              <Btn size="sm" icon={<IconTerminal2 {...ico} />} onClick={openConsole}>
                Open in console
              </Btn>
              {editable && (
                <Btn
                  size="sm"
                  icon={<IconPlus {...ico} />}
                  onClick={() => setPending((p) => addInsert(p))}
                  disabled={applying}
                >
                  Add row
                </Btn>
              )}
              <Btn size="sm" icon={<IconRefresh {...ico} />} onClick={load} disabled={busy}>
                Refresh
              </Btn>
              {extraActs}
            </div>
          </div>
        )}
        {table && (
          <div className="qb-lock" inert={applying}>
            <QueryBar
              columns={allColumns}
              filters={filters}
              sorts={sorts}
              onFilters={changeFilters}
              onSorts={changeSorts}
              meta={
                result ? (
                  <>
                    <span className="num">
                      <b>{formatCount(shown)}</b>
                      {filters.length > 0 && matchCount !== null
                        ? ` of ${formatCount(matchCount)} matching`
                        : " rows on this page"}
                    </span>
                    <span className="num">
                      <b>{result.ms}</b> ms
                    </span>
                  </>
                ) : undefined
              }
            />
          </div>
        )}
        {main}
        <p className="faint tb-note">
          {editable
            ? "Double-click a cell, or press Enter on it, to edit. Changes stay pending until you review and apply them."
            : `Read mode.${whyReadOnly ? ` ${whyReadOnly}` : ""}`}{" "}
          Click a header to sort, Shift+click to add a sort. This view does not show rows hidden by
          row-level security.
        </p>
      </div>
      <ReviewDialog
        open={review}
        onOpenChange={setReview}
        summary={summary(pending)}
        statements={statements}
        failure={applyError}
        busy={applying}
        onApply={apply}
      />
      <Modal
        open={switchTo !== null}
        onOpenChange={(o) => {
          if (!o) setSwitchTo(null);
        }}
        title="Discard pending changes?"
        description={`You have ${changeCount(pending)} pending ${changeCount(pending) === 1 ? "change" : "changes"} in ${qualified}. Opening another table discards them.`}
        footer={
          <>
            <Btn onClick={() => setSwitchTo(null)}>Keep editing</Btn>
            <Btn
              kind="danger"
              onClick={() => {
                if (switchTo) choose(switchTo);
                setSwitchTo(null);
              }}
            >
              Discard and switch
            </Btn>
          </>
        }
      />
      <Modal
        open={consoleSql !== null}
        onOpenChange={(o) => {
          if (!o) setConsoleSql(null);
        }}
        title="Open in console"
        description="This is the query the sheet shows: its filters, sort and visible columns. Run it, or keep editing it in the console."
        wide
        footer={
          <>
            <Btn
              icon={<IconCopy {...ico} />}
              onClick={() => {
                if (consoleSql) void navigator.clipboard?.writeText(consoleSql);
              }}
            >
              Copy SQL
            </Btn>
            {onOpenConsole && (
              <Btn
                kind="primary"
                icon={<IconTerminal2 {...ico} />}
                onClick={() => {
                  if (consoleSql) putConsoleSql(consoleSql);
                  setConsoleSql(null);
                  onOpenConsole();
                }}
              >
                Run in console
              </Btn>
            )}
          </>
        }
      >
        <pre className="sqlb">{consoleSql ? <SqlText sql={consoleSql} /> : null}</pre>
      </Modal>
    </div>
  );
}
