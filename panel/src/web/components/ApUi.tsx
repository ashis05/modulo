import type { ReactNode } from "react";
import { cx } from "./ui";

// Small opaque building blocks for the app pages: a table in a panel,
// its loading skeleton, and the banner with the accent rule. Styles are in styles/app-pages.css.

export type ApCol = { h: string; cls?: string };

export function ApTable({
  cols,
  children,
  label,
}: {
  cols: (string | ApCol)[];
  children: ReactNode;
  label: string;
}) {
  return (
    <div className="ap-panel">
      <table className="ap-t" aria-label={label}>
        <thead>
          <tr>
            {cols.map((c) => {
              const col = typeof c === "string" ? { h: c, cls: "" } : c;
              return (
                <th key={col.h || col.cls} className={col.cls} scope="col">
                  {col.h || <span className="sr-only">Actions</span>}
                </th>
              );
            })}
          </tr>
        </thead>
        <tbody>{children}</tbody>
      </table>
    </div>
  );
}

export function ApTableSkeleton({
  cols,
  rows = 3,
  label = "Loading",
}: {
  cols: (string | ApCol)[];
  rows?: number;
  label?: string;
}) {
  return (
    <ApTable cols={cols} label={label}>
      {Array.from({ length: rows }, (_, r) => (
        // biome-ignore lint/suspicious/noArrayIndexKey: static placeholder rows
        <tr key={r}>
          {cols.map((c) => (
            <td key={typeof c === "string" ? c : c.h + (c.cls ?? "")}>
              <span className="ap-sk w-2/3" aria-hidden="true" />
            </td>
          ))}
        </tr>
      ))}
    </ApTable>
  );
}

export function ApBlockSkeleton() {
  return <div className="ap-sk block" aria-hidden="true" />;
}

// The banner: an accent rule on the left, amber for "saved but not live", red for errors.
export function ApBan({
  tone,
  acts,
  children,
  className,
}: {
  tone?: "warn" | "bad";
  acts?: ReactNode;
  children: ReactNode;
  className?: string;
}) {
  return (
    <div className={cx("ap-ban", tone, className)} role={tone === "bad" ? "alert" : undefined}>
      <div>{children}</div>
      {acts && <div className="acts">{acts}</div>}
    </div>
  );
}

// Empty state inside a panel: a title and one line, no illustration.
export function ApEmpty({ title, children }: { title: string; children?: ReactNode }) {
  return (
    <div className="ap-panel">
      <div className="ap-empty">
        <b>{title}</b>
        {children}
      </div>
    </div>
  );
}
