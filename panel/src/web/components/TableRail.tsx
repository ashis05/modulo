import type { DbSchemaTable } from "@shared/contracts";
import { IconEye, IconSearch, IconTable } from "@tabler/icons-react";
import { useEffect, useMemo, useRef, useState } from "react";
import { formatCount } from "../lib/dbRequest";
import { cx, ico, Skeleton } from "./ui";

// The table rail of the Tables page: tables grouped by schema, a filter box, the estimated
// row count of each. Opaque (a plain surface), like the grid next to it.

export type TableRef = { schema: string; name: string };

export const sameTable = (a: TableRef | null, b: TableRef) =>
  a?.schema === b.schema && a?.name === b.name;

export function groupBySchema(tables: DbSchemaTable[]): [string, DbSchemaTable[]][] {
  const m = new Map<string, DbSchemaTable[]>();
  for (const t of tables) m.set(t.schema, [...(m.get(t.schema) ?? []), t]);
  return [...m.entries()];
}

// Case-insensitive match on the table name or "schema.name".
export function filterTables(tables: DbSchemaTable[], q: string): DbSchemaTable[] {
  const needle = q.trim().toLowerCase();
  if (!needle) return tables;
  return tables.filter((t) => `${t.schema}.${t.name}`.toLowerCase().includes(needle));
}

const KIND_LABEL: Record<string, string> = {
  view: "view",
  matview: "materialized view",
  foreign: "foreign table",
  partitioned: "partitioned",
};

export function TableRail({
  tables,
  selected,
  onPick,
  loading,
}: {
  tables: DbSchemaTable[];
  selected: TableRef | null;
  onPick: (t: DbSchemaTable) => void;
  loading?: boolean;
}) {
  const [q, setQ] = useState("");
  const input = useRef<HTMLInputElement>(null);
  const shown = useMemo(() => filterTables(tables, q), [tables, q]);
  const groups = useMemo(() => groupBySchema(shown), [shown]);

  // "/" jumps to the filter box, unless a field already has the focus.
  useEffect(() => {
    const on = (e: KeyboardEvent) => {
      if (e.key !== "/" || e.ctrlKey || e.metaKey || e.altKey) return;
      if (/INPUT|TEXTAREA|SELECT/.test((e.target as HTMLElement).tagName)) return;
      if ((e.target as HTMLElement).isContentEditable) return;
      e.preventDefault();
      input.current?.focus();
    };
    document.addEventListener("keydown", on);
    return () => document.removeEventListener("keydown", on);
  }, []);

  return (
    <nav className="rail" aria-label="Tables">
      <div className="srch">
        <IconSearch {...ico} />
        <input
          ref={input}
          type="search"
          placeholder="Find table"
          aria-label="Find table"
          autoComplete="off"
          spellCheck={false}
          value={q}
          onChange={(e) => setQ(e.target.value)}
          onKeyDown={(e) => {
            if (e.key === "Enter" && shown[0]) onPick(shown[0]);
            else if (e.key === "Escape") {
              setQ("");
              e.currentTarget.blur();
            }
          }}
        />
        <span className="kbd" aria-hidden="true">
          /
        </span>
      </div>
      <div className="rl">
        {loading && <Skeleton w="100%" h={120} />}
        {!loading && shown.length === 0 && <div className="rail-none sm">No tables match</div>}
        {groups.map(([schema, list]) => (
          <div key={schema} className="rg">
            <div className="label rgh">{schema}</div>
            {list.map((t) => {
              const on = sameTable(selected, t);
              return (
                <button
                  key={`${t.schema}.${t.name}`}
                  type="button"
                  className={cx("ri", on && "on")}
                  aria-current={on ? "true" : undefined}
                  onClick={() => onPick(t)}
                >
                  <b>
                    {t.kind === "view" || t.kind === "matview" ? (
                      <IconEye {...ico} />
                    ) : (
                      <IconTable {...ico} />
                    )}
                    <span className="rn-t">{t.name}</span>
                  </b>
                  {t.rows !== undefined && <span className="rc">~{formatCount(t.rows)}</span>}
                  {KIND_LABEL[t.kind] && <span className="rs">{KIND_LABEL[t.kind]}</span>}
                </button>
              );
            })}
          </div>
        ))}
      </div>
      <div className="rf label">
        {tables.length} {tables.length === 1 ? "table" : "tables"} · row counts are estimates
      </div>
    </nav>
  );
}
