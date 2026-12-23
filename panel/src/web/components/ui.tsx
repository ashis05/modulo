import { IconArrowLeft, IconLoader2 } from "@tabler/icons-react";
import { Link } from "@tanstack/react-router";
import type { ComponentProps, ReactNode } from "react";
import { ENSO_RING } from "../lib/brandArt";
import { errorMessage } from "../lib/errors";

export const ico = { className: "ico", stroke: 1.75 } as const;

export function cx(...parts: (string | false | null | undefined)[]) {
  return parts.filter(Boolean).join(" ");
}

type BtnProps = ComponentProps<"button"> & {
  kind?: "primary" | "ghost" | "danger";
  size?: "sm" | "lg";
  icon?: ReactNode;
  loading?: boolean;
};

export function Btn({ kind, size, icon, loading, children, className, ...rest }: BtnProps) {
  return (
    <button
      type="button"
      {...rest}
      disabled={rest.disabled || loading}
      aria-busy={loading || undefined}
      className={cx("btn", kind, size, loading && "loading", !children && "icon", className)}
    >
      {loading ? <IconLoader2 {...ico} /> : icon}
      {children}
    </button>
  );
}

export function Tag({ children, tone }: { children: ReactNode; tone?: "accent" | "bad" }) {
  return <span className={cx("tag", tone)}>{children}</span>;
}

export function Avatar({
  login,
  image,
  small,
}: {
  login: string | null;
  image?: string | null;
  small?: boolean;
}) {
  const initials = (login ?? "?").slice(0, 2).toUpperCase();
  if (image) {
    return (
      <img
        src={image}
        alt=""
        referrerPolicy="no-referrer"
        className={cx("avatar", small && "sm")}
        style={{ objectFit: "cover" }}
      />
    );
  }
  return (
    <span className={cx("avatar", small && "sm")} aria-hidden="true">
      {initials}
    </span>
  );
}

/* Modulo mark (Ensō cut): paths from design/brand/modulo/final (mark.svg 24px and up, mark-16.svg below).
   The ring takes the ink colour (currentColor, set by the parent); the slash is always --brand-cut. */
export function Mark({ size = 22 }: { size?: number }) {
  const small = size < 24;
  return (
    <svg
      className="mark"
      width={size}
      height={size}
      viewBox={small ? "0 0 16 16" : "0 0 64 64"}
      fill="none"
      role="img"
      aria-label="modulo"
    >
      <title>modulo</title>
      {small ? (
        <>
          <path
            d="M11.81 3.41A5.6 5.6 0 1 1 5.39 3.41"
            stroke="currentColor"
            strokeWidth="2.4"
            strokeLinecap="round"
          />
          <path
            d="M4.4 14.6L11.2 1.4"
            stroke="var(--brand-cut)"
            strokeWidth="2"
            strokeLinecap="round"
          />
        </>
      ) : (
        <>
          <path d={ENSO_RING} fill="currentColor" />
          <path
            className="enso-cut"
            d="M17 59L44 5"
            stroke="var(--brand-cut)"
            strokeWidth="5.2"
            strokeLinecap="round"
          />
        </>
      )}
    </svg>
  );
}

export { PageHeader } from "./PageHeader";

export function Backlink({ to, children }: { to: string; children: ReactNode }) {
  return (
    <Link to={to} className="backlink">
      <IconArrowLeft {...ico} />
      {children}
    </Link>
  );
}

export function Rise({ i, children }: { i: number; children: ReactNode }) {
  return (
    <div className="rise" style={{ "--i": i } as React.CSSProperties}>
      {children}
    </div>
  );
}

export function Empty({
  icon,
  title,
  children,
  action,
}: {
  icon: ReactNode;
  title: string;
  children?: ReactNode;
  action?: ReactNode;
}) {
  return (
    <div className="empty rise" style={{ "--i": 1 } as React.CSSProperties}>
      <div className="box">
        <span className="x x1" />
        <span className="x x2" />
        <span className="x x3" />
        <span className="x x4" />
        <div className="glyph">{icon}</div>
        <h3>{title}</h3>
        {children && <p>{children}</p>}
        {action}
      </div>
    </div>
  );
}

export function Banner({
  tone,
  icon,
  children,
  acts,
}: {
  tone?: "bad" | "run" | "ok" | "info";
  icon?: ReactNode;
  children: ReactNode;
  acts?: ReactNode;
}) {
  return (
    <div className={cx("banner", tone)} role={tone === "bad" ? "alert" : undefined}>
      {icon}
      <div>{children}</div>
      {acts && <div className="acts">{acts}</div>}
    </div>
  );
}

export function ErrorBanner({ error, retry }: { error: unknown; retry?: () => void }) {
  return (
    <Banner
      tone="bad"
      acts={
        retry && (
          <Btn size="sm" onClick={retry}>
            Try again
          </Btn>
        )
      }
    >
      <b>Couldn't load this.</b> {errorMessage(error)}
    </Banner>
  );
}

export function Field({
  label,
  hint,
  error,
  children,
}: {
  label: string;
  hint?: ReactNode;
  error?: boolean;
  children: ReactNode;
}) {
  return (
    // biome-ignore lint/a11y/noLabelWithoutControl: the control is passed in as children
    <label className="field">
      <span>{label}</span>
      {children}
      {hint && <span className={cx("hint", error && "err")}>{hint}</span>}
    </label>
  );
}

export function TextInput({
  icon,
  mono,
  error,
  className,
  ...rest
}: ComponentProps<"input"> & { icon?: ReactNode; mono?: boolean; error?: boolean }) {
  return (
    <div className={cx("input", mono && "mono", error && "error", className)}>
      {icon}
      <input {...rest} aria-invalid={error || undefined} />
    </div>
  );
}

export type Col = { h: string; cls?: string };

export function Table({
  cols,
  children,
  label,
  stack,
}: {
  cols: (string | Col)[];
  children: ReactNode;
  label: string;
  // On phones, show each row as a small card instead of a wide table.
  stack?: boolean;
}) {
  return (
    <div className="table-wrap">
      <table className={stack ? "t t-stack" : "t"} aria-label={label}>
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

export function Skeleton({ w, h = 14, mt }: { w: string; h?: number; mt?: number }) {
  return <div className="sk" style={{ width: w, height: h, marginTop: mt }} aria-hidden="true" />;
}

export function TableSkeleton({ rows = 3, cols }: { rows?: number; cols: (string | Col)[] }) {
  return (
    <Table cols={cols} label="Loading">
      {Array.from({ length: rows }, (_, r) => (
        // biome-ignore lint/suspicious/noArrayIndexKey: static placeholder rows
        <tr key={r}>
          {cols.map((c) => (
            <td key={typeof c === "string" ? c : c.h + (c.cls ?? "")}>
              <Skeleton w="70%" h={12} />
            </td>
          ))}
        </tr>
      ))}
    </Table>
  );
}

const rtf = new Intl.RelativeTimeFormat("en", { numeric: "auto" });

export function ago(iso: string | Date): string {
  const secs = Math.round((new Date(iso).getTime() - Date.now()) / 1000);
  const steps: [Intl.RelativeTimeFormatUnit, number][] = [
    ["day", 86400],
    ["hour", 3600],
    ["minute", 60],
  ];
  for (const [unit, size] of steps) {
    if (Math.abs(secs) >= size) return rtf.format(Math.round(secs / size), unit);
  }
  return "just now";
}

export function dateLabel(iso: string | Date): string {
  return new Date(iso).toLocaleDateString("en", { month: "short", day: "numeric" });
}

export function Time({ iso }: { iso: string | Date }) {
  const d = new Date(iso);
  return (
    <time dateTime={d.toISOString()} title={d.toLocaleString()}>
      {ago(d)}
    </time>
  );
}
