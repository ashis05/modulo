import type { DbColumn, DbFilter } from "@shared/contracts";
import {
  IconArrowDown,
  IconArrowUp,
  IconBookmark,
  IconChevronDown,
  IconColumns3,
  IconPlus,
  IconTrash,
  IconX,
} from "@tabler/icons-react";
import { Popover } from "radix-ui";
import { type ReactNode, useState } from "react";
import { FILTER_OPS, needsValue } from "../lib/filters";
import {
  addFilter,
  filterValueText,
  flipSort,
  MAX_FILTERS,
  makeFilter,
  opLabel,
  type SortKey,
} from "../lib/queryModel";
import {
  type ColumnPrefs,
  moveColumn,
  NO_PREFS,
  type SavedView,
  visibleColumns,
} from "../lib/tablePrefs";
import { Btn, cx, ico } from "./ui";

// The query bar of the Tables page: filter and sort chips, "Add filter", and the result meta.
// The three menus (views, columns, add filter) are popovers. Opaque row, like the grid.

// ---- chips ---------------------------------------------------------------------------------

export function QueryBar({
  columns,
  filters,
  sorts,
  onFilters,
  onSorts,
  meta,
}: {
  columns: DbColumn[];
  filters: DbFilter[];
  sorts: SortKey[];
  onFilters: (f: DbFilter[]) => void;
  onSorts: (s: SortKey[]) => void;
  meta?: ReactNode;
}) {
  return (
    <section className="qb" aria-label="Filters and sort">
      {filters.map((f, i) => (
        // biome-ignore lint/suspicious/noArrayIndexKey: two identical filters are allowed, the index tells them apart
        <span className="fc" key={`${f.column}:${f.op}:${filterValueText(f)}:${i}`}>
          <span className="cn">{f.column}</span>
          <em>{opLabel(f.op)}</em>
          {needsValue(f.op) && <strong>{filterValueText(f)}</strong>}
          <button
            type="button"
            aria-label={`Remove filter on ${f.column}`}
            onClick={() => onFilters(filters.filter((_, j) => j !== i))}
          >
            <IconX {...ico} />
          </button>
        </span>
      ))}
      <AddFilter
        columns={columns}
        disabled={filters.length >= MAX_FILTERS}
        onAdd={(f) => onFilters(addFilter(filters, f))}
      />
      {sorts.map((s, i) => (
        <span className="fc sortc" key={s.column}>
          <button
            type="button"
            className="flip"
            title="Flip direction"
            aria-label={`Sort by ${s.column}, ${s.dir === "asc" ? "ascending" : "descending"}. Flip direction`}
            onClick={() => onSorts(flipSort(sorts, i))}
          >
            <span className="cn">sort</span>
            <strong>{s.column}</strong>
            <em>{s.dir === "asc" ? "asc ↑" : "desc ↓"}</em>
          </button>
          <button
            type="button"
            aria-label={`Remove sort on ${s.column}`}
            onClick={() => onSorts(sorts.filter((_, j) => j !== i))}
          >
            <IconX {...ico} />
          </button>
        </span>
      ))}
      {filters.length > 1 && (
        <button type="button" className="clr" onClick={() => onFilters([])}>
          Clear filters
        </button>
      )}
      {meta && <span className="meta5">{meta}</span>}
    </section>
  );
}

function AddFilter({
  columns,
  disabled,
  onAdd,
}: {
  columns: DbColumn[];
  disabled: boolean;
  onAdd: (f: DbFilter) => void;
}) {
  const [open, setOpen] = useState(false);
  const [column, setColumn] = useState("");
  const [op, setOp] = useState("eq");
  const [value, setValue] = useState("");
  const [bad, setBad] = useState(false);
  const col = column || columns[0]?.name || "";

  const submit = () => {
    const f = makeFilter(col, op, value);
    if (!f) {
      setBad(true);
      return;
    }
    onAdd(f);
    setOpen(false);
    setValue("");
    setBad(false);
  };

  return (
    <Popover.Root open={open} onOpenChange={setOpen}>
      <Popover.Trigger asChild>
        <button type="button" className="addf" disabled={disabled || columns.length === 0}>
          <IconPlus {...ico} />
          Add filter
        </button>
      </Popover.Trigger>
      <Popover.Portal>
        <Popover.Content
          className="menu pop pf"
          align="start"
          sideOffset={6}
          aria-label="Add a filter"
        >
          <form
            onSubmit={(e) => {
              e.preventDefault();
              submit();
            }}
          >
            <label>
              <span className="label">Column</span>
              <select className="input" value={col} onChange={(e) => setColumn(e.target.value)}>
                {columns.map((c) => (
                  <option key={c.name} value={c.name}>
                    {c.name} ({c.type})
                  </option>
                ))}
              </select>
            </label>
            <div className="rw">
              <label>
                <span className="label">Operator</span>
                <select className="input" value={op} onChange={(e) => setOp(e.target.value)}>
                  {FILTER_OPS.map((o) => (
                    <option key={o.value} value={o.value}>
                      {o.label}
                    </option>
                  ))}
                </select>
              </label>
              {needsValue(op) && (
                <label>
                  <span className="label">{op === "in" ? "Values, comma separated" : "Value"}</span>
                  <input
                    className={cx("input mono", bad && "error")}
                    value={value}
                    maxLength={1024}
                    autoComplete="off"
                    spellCheck={false}
                    placeholder={op === "in" ? "a, b, c" : "value"}
                    onChange={(e) => {
                      setValue(e.target.value);
                      setBad(false);
                    }}
                  />
                </label>
              )}
            </div>
            {bad && <p className="pf-err sm">Enter a value first.</p>}
            <div className="pf-acts">
              <Btn size="sm" onClick={() => setOpen(false)}>
                Cancel
              </Btn>
              <Btn kind="primary" size="sm" type="submit">
                Add filter
              </Btn>
            </div>
          </form>
        </Popover.Content>
      </Popover.Portal>
    </Popover.Root>
  );
}

// ---- saved views ---------------------------------------------------------------------------

function viewNote(v: SavedView): string {
  const f = v.filters.length;
  const bits = [
    f === 0 ? "no filters" : `${f} filter${f === 1 ? "" : "s"}`,
    v.sort[0] ? `by ${v.sort[0].column}` : "",
    v.hidden.length ? `${v.hidden.length} hidden` : "",
  ];
  return bits.filter(Boolean).join(" · ");
}

export function ViewsMenu({
  views,
  current,
  onApply,
  onSave,
  onDelete,
}: {
  views: SavedView[];
  current: string | null;
  onApply: (v: SavedView) => void;
  onSave: (name: string) => void;
  onDelete: (name: string) => void;
}) {
  const [open, setOpen] = useState(false);
  const [name, setName] = useState("");
  return (
    <Popover.Root open={open} onOpenChange={setOpen}>
      <Popover.Trigger asChild>
        <Btn size="sm" icon={<IconBookmark {...ico} />}>
          {current ?? "Unsaved view"}
          <IconChevronDown {...ico} />
        </Btn>
      </Popover.Trigger>
      <Popover.Portal>
        <Popover.Content
          className="menu pop vw"
          align="end"
          sideOffset={6}
          aria-label="Saved views"
        >
          <div className="ph label">Saved views</div>
          {views.length === 0 && <div className="vw-none sm">No saved views yet.</div>}
          {views.map((v) => (
            <div className="vw-row" key={v.name}>
              <button
                type="button"
                className={cx("mi vw-item", current === v.name && "cur")}
                onClick={() => {
                  onApply(v);
                  setOpen(false);
                }}
              >
                <span>
                  {v.name}
                  {current === v.name ? " ✓" : ""}
                </span>
                <span className="sm vw-desc">{viewNote(v)}</span>
              </button>
              <Btn
                kind="ghost"
                size="sm"
                icon={<IconTrash {...ico} />}
                aria-label={`Delete view ${v.name}`}
                onClick={() => onDelete(v.name)}
              />
            </div>
          ))}
          <hr />
          <form
            className="vw-save"
            onSubmit={(e) => {
              e.preventDefault();
              const n = name.trim();
              if (!n) return;
              onSave(n);
              setName("");
              setOpen(false);
            }}
          >
            <input
              className="input"
              aria-label="Name for the new view"
              placeholder="Save current as view…"
              maxLength={60}
              value={name}
              onChange={(e) => setName(e.target.value)}
            />
            <Btn size="sm" type="submit" disabled={!name.trim()}>
              Save
            </Btn>
          </form>
        </Popover.Content>
      </Popover.Portal>
    </Popover.Root>
  );
}

// ---- columns ---------------------------------------------------------------------------------

export function ColumnsMenu({
  columns,
  prefs,
  onChange,
}: {
  columns: DbColumn[];
  prefs: ColumnPrefs;
  onChange: (p: ColumnPrefs) => void;
}) {
  const shown = visibleColumns(columns, prefs);
  const shownNames = new Set(shown.map((c) => c.name));
  const names = columns.map((c) => c.name);
  const full = [
    ...prefs.order.filter((n) => names.includes(n)),
    ...names.filter((n) => !prefs.order.includes(n)),
  ];
  const ordered = full
    .map((n) => columns.find((c) => c.name === n))
    .filter((c): c is DbColumn => !!c);
  const hiddenCount = columns.length - shown.length;

  const toggle = (name: string) => {
    const hidden = shownNames.has(name)
      ? shown.length > 1
        ? [...prefs.hidden.filter((h) => names.includes(h)), name]
        : prefs.hidden
      : prefs.hidden.filter((h) => h !== name);
    onChange({ ...prefs, hidden });
  };

  return (
    <Popover.Root>
      <Popover.Trigger asChild>
        <Btn size="sm" icon={<IconColumns3 {...ico} />}>
          Columns{hiddenCount > 0 ? ` (${hiddenCount} hidden)` : ""}
          <IconChevronDown {...ico} />
        </Btn>
      </Popover.Trigger>
      <Popover.Portal>
        <Popover.Content className="menu pop cm" align="end" sideOffset={6} aria-label="Columns">
          <div className="ph label">Visible columns</div>
          <div className="cm-list">
            {ordered.map((c, i) => (
              <div className="cm-row" key={c.name}>
                <label className="mi">
                  <input
                    type="checkbox"
                    className="cb"
                    checked={shownNames.has(c.name)}
                    onChange={() => toggle(c.name)}
                  />
                  <span className="mono">{c.name}</span>
                  <span className="sm cm-ty">{c.type}</span>
                </label>
                <Btn
                  kind="ghost"
                  size="sm"
                  icon={<IconArrowUp {...ico} />}
                  aria-label={`Move ${c.name} up`}
                  disabled={i === 0}
                  onClick={() =>
                    onChange({ ...prefs, order: moveColumn(prefs.order, names, c.name, -1) })
                  }
                />
                <Btn
                  kind="ghost"
                  size="sm"
                  icon={<IconArrowDown {...ico} />}
                  aria-label={`Move ${c.name} down`}
                  disabled={i === ordered.length - 1}
                  onClick={() =>
                    onChange({ ...prefs, order: moveColumn(prefs.order, names, c.name, 1) })
                  }
                />
              </div>
            ))}
          </div>
          <hr />
          <button type="button" className="mi" onClick={() => onChange(NO_PREFS)}>
            Show all, original order
          </button>
        </Popover.Content>
      </Popover.Portal>
    </Popover.Root>
  );
}
