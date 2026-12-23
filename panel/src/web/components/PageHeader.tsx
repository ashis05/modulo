import type { ReactNode } from "react";

// The page header: optional mono label, the title, a sub line, and actions on the right.
// Same props the pages already pass; `label` is the eyebrow ("app", "database").
export function PageHeader({
  title,
  sub,
  acts,
  label,
}: {
  title: string;
  sub?: ReactNode;
  acts?: ReactNode;
  label?: string;
}) {
  return (
    <div className="ph rise">
      <div className="ph-main">
        {label && <div className="label">{label}</div>}
        <h1>{title}</h1>
        {sub && <div className="sub">{sub}</div>}
      </div>
      {acts && <div className="ph-act">{acts}</div>}
    </div>
  );
}
