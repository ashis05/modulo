import {
  IconArrowLeft,
  IconLayoutSidebarLeftCollapse,
  IconLayoutSidebarLeftExpand,
  IconLock,
} from "@tabler/icons-react";
import { Link, useRouterState } from "@tanstack/react-router";
import { Tooltip } from "radix-ui";
import { type ReactNode, useEffect, useLayoutEffect, useRef, useState } from "react";
import { createPortal } from "react-dom";
import { useInstance } from "../lib/instance";
import { isItemActive, type NavItem, restOf } from "../lib/nav";
import { sidebar, useSidebarCollapsed } from "../lib/sidebarState";
import { cx, ico } from "./ui";

// Floating glass sidebar: 232 px, 56 px collapsed (the 62 px rail in shell.css is its
// 232 px minus the layout; see shell.css). One sidebar is on screen at a time: the project
// sections, an app, or a database. Items the role can't open stay visible with a lock and the
// reason; the API refuses either way.

export const SIDEBAR_SLOT = "sidebar-slot";

export type SidebarAccess = {
  loading: boolean;
  can: (action: string) => boolean;
  needs: (action: string) => string | undefined;
};

function useBodyClass(name: string, on: boolean) {
  useEffect(() => {
    if (!on) return;
    document.body.classList.add(name);
    return () => document.body.classList.remove(name);
  }, [name, on]);
}

export function Sidebar({
  label,
  base,
  items,
  back,
  title,
  sub,
  status,
  counts,
  access,
  autoCollapse,
}: {
  label: string;
  /** The layout's path, e.g. /projects/blog. Item links are `${base}/${seg}`. */
  base: string;
  items: readonly NavItem[];
  back: { href: string; label: string };
  title: ReactNode;
  sub?: ReactNode;
  status?: ReactNode;
  counts?: Record<string, number | undefined>;
  access?: SidebarAccess;
  /** True on the page that wants the room (the Tables grid): folds the sidebar, then restores it. */
  autoCollapse?: boolean;
}) {
  const instance = useInstance();
  const pathname = useRouterState({ select: (s) => s.location.pathname });
  const collapsed = useSidebarCollapsed();
  const rest = restOf(pathname, base);
  const list = useRef<HTMLElement>(null);
  const pill = useRef<HTMLDivElement>(null);
  const activeId = items.find((i) => isItemActive(i, rest))?.id;

  useBodyClass("has-side", true);
  useBodyClass("collapsed", collapsed);

  useEffect(() => {
    if (!autoCollapse) return;
    sidebar.enterTables();
    return () => sidebar.leaveTables();
  }, [autoCollapse]);

  // The pill sits on the active row (translateY); no active row hides it.
  // biome-ignore lint/correctness/useExhaustiveDependencies: items.length re-measures when a kind's list loads
  useLayoutEffect(() => {
    const p = pill.current;
    const el = list.current?.querySelector<HTMLElement>("[data-on]");
    if (!p) return;
    if (!el) {
      p.style.opacity = "0";
      return;
    }
    p.style.transform = `translateY(${el.offsetTop}px)`;
    p.style.opacity = "1";
    if (!p.dataset.placed) requestAnimationFrame(() => p.setAttribute("data-placed", "1"));
  }, [activeId, items.length]);

  // The aside lives in the shell's #sidebar-slot, a sibling of <main>, so it is a top-level
  // landmark and no transformed ancestor can break its fixed position.
  const [slot, setSlot] = useState<HTMLElement | null>(null);
  useEffect(() => setSlot(document.getElementById(SIDEBAR_SLOT)), []);

  const aside = (
    <aside className="sb glass-side" aria-label={label}>
      <div className="sb-head">
        <Link to={back.href} className="sb-back" title={back.label}>
          <IconArrowLeft {...ico} />
          <span>{back.label}</span>
        </Link>
        <div className="sb-title">{title}</div>
        {status && <div className="sb-status">{status}</div>}
        {sub && <div className="sb-sub">{sub}</div>}
      </div>
      <nav className="sb-list" aria-label={`${label} navigation`} ref={list}>
        <div className="sb-pill" ref={pill} aria-hidden="true" />
        {items.map((it) => {
          const on = it.id === activeId;
          const href = it.seg ? `${base}/${it.seg}` : base;
          const Icon = it.icon;
          const locked = !!it.action && !!access && !access.loading && !access.can(it.action);
          const role = locked && it.action ? access?.needs(it.action) : undefined;
          const tip = locked
            ? collapsed
              ? `${it.label}: ${role ? `needs the ${role} role` : "not available"}`
              : role
                ? `Needs the ${role} role`
                : "Not available"
            : collapsed
              ? it.label
              : null;
          const count = counts?.[it.id];
          const body = (
            <>
              <Icon {...ico} />
              <span className="t">{it.label}</span>
              {count !== undefined && !locked && <span className="cnt">{count}</span>}
              {locked && <IconLock {...ico} className="ico lock" />}
            </>
          );
          const node = locked ? (
            // biome-ignore lint/a11y/useSemanticElements: a disabled link has no href, so it cannot be an <a>
            <span
              className="sb-item locked"
              role="link"
              aria-disabled="true"
              aria-label={collapsed ? it.label : undefined}
              tabIndex={0}
            >
              {body}
            </span>
          ) : (
            <Link
              to={href}
              className={cx("sb-item", on && "on")}
              data-on={on ? "" : undefined}
              aria-current={on ? "page" : undefined}
              aria-label={collapsed ? it.label : undefined}
            >
              {body}
            </Link>
          );
          if (!tip)
            return (
              <div key={it.id} className="sb-row">
                {node}
              </div>
            );
          return (
            <Tooltip.Root key={it.id}>
              <Tooltip.Trigger asChild>{node}</Tooltip.Trigger>
              <Tooltip.Portal>
                <Tooltip.Content className="tip" side="right" sideOffset={10}>
                  {tip}
                </Tooltip.Content>
              </Tooltip.Portal>
            </Tooltip.Root>
          );
        })}
      </nav>
      <div className="sb-foot">
        <span className="host">{instance.name}</span>
        <button
          type="button"
          className="sb-collapse"
          aria-expanded={!collapsed}
          aria-label={collapsed ? "Expand sidebar" : "Collapse sidebar"}
          title={collapsed ? "Expand sidebar" : "Collapse sidebar"}
          onClick={() => sidebar.toggle()}
        >
          {collapsed ? (
            <IconLayoutSidebarLeftExpand {...ico} />
          ) : (
            <IconLayoutSidebarLeftCollapse {...ico} />
          )}
        </button>
      </div>
    </aside>
  );
  if (typeof document === "undefined") return aside; // server render (tests)
  return slot ? createPortal(aside, slot) : null;
}
