import { readFileSync } from "node:fs";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { Tooltip } from "radix-ui";
import { createElement } from "react";
import { renderToStaticMarkup } from "react-dom/server";
import { beforeEach, describe, expect, it, vi } from "vitest";

// The sidebar reads the router's pathname and renders router Links.
let pathname = "/projects/blog/databases/main/tables";
vi.mock("@tanstack/react-router", () => ({
  Link: ({
    children,
    className,
    to,
    ...rest
  }: {
    children: unknown;
    className?: string;
    to: string;
  }) => createElement("a", { className, href: to, ...rest }, children as never),
  useRouterState: ({ select }: { select: (s: unknown) => unknown }) =>
    select({ location: { pathname } }),
}));

import { HOLD_MS, HOLD_MS_REDUCED, HoldButton, holdMs } from "../src/web/components/HoldButton";
import { navbarItems } from "../src/web/components/Navbar";
import { Sidebar } from "../src/web/components/Sidebar";
import {
  ADMIN_NAVBAR,
  APP_NAV,
  activeItem,
  DB_NAV,
  dbNav,
  isItemActive,
  kindGuard,
  NAVBAR,
  navbarKey,
  PROJECT_NAV,
  resolveDbSection,
  restOf,
} from "../src/web/lib/nav";
import {
  COLLAPSED_KEY,
  collapsedOf,
  enterTables,
  leaveTables,
  readManual,
  sidebar,
  toggle,
} from "../src/web/lib/sidebarState";

const read = (p: string) => readFileSync(new URL(p, import.meta.url), "utf8");

describe("nav tables", () => {
  it("project, app and database sidebars have the expected items", () => {
    expect(PROJECT_NAV.map((i) => i.label)).toEqual([
      "Overview",
      "Approvals",
      "Databases",
      "Crates",
      "Migrations",
      "Backups",
      "Members",
      "Audit",
      "Cloudflare",
      "Settings",
    ]);
    expect(APP_NAV.map((i) => i.label)).toEqual([
      "Overview",
      "Builds",
      "Deployments",
      "Migrations",
      "Runtime logs",
      "Metrics",
      "Environment",
      "Domains",
      "Settings",
    ]);
    expect(APP_NAV.some((i) => i.action)).toBe(false); // no app item is gated
  });

  it("each database kind gets its own list; items a kind lacks are hidden, not locked", () => {
    expect(dbNav("postgres").map((i) => i.label)).toEqual([
      "Tables",
      "Console",
      "Access",
      "Connect",
      "Logs",
      "Metrics",
      "Backups",
    ]);
    expect(dbNav("redis").map((i) => i.label)).toEqual([
      "Keys",
      "Access",
      "Connect",
      "Logs",
      "Metrics",
      "Backups",
    ]);
    expect(DB_NAV.filter((i) => i.seg === "keys")).toHaveLength(1); // one /keys: the Redis browser
  });

  it("gating matches the API's actions", () => {
    const act = (n: { id: string; action?: string }[], id: string) =>
      n.find((i) => i.id === id)?.action;
    expect(act([...PROJECT_NAV], "members")).toBe("member.manage");
    expect(act([...PROJECT_NAV], "cloudflare")).toBe("cloudflare.manage");
    expect(act([...DB_NAV], "metrics")).toBe("metrics.view");
    expect(act([...DB_NAV], "logs")).toBe("database.logs");
    expect(act([...DB_NAV], "access")).toBe("database.connect_read");
  });

  it("the active item follows the path, including Builds on the build logs pages", () => {
    const rest = (p: string) => restOf(p, "/projects/blog/apps/web");
    expect(activeItem(APP_NAV, rest("/projects/blog/apps/web"))?.id).toBe("overview");
    expect(activeItem(APP_NAV, rest("/projects/blog/apps/web/"))?.id).toBe("overview");
    expect(activeItem(APP_NAV, rest("/projects/blog/apps/web/deployments/abc"))?.id).toBe(
      "deployments",
    );
    expect(activeItem(APP_NAV, rest("/projects/blog/apps/web/build"))?.id).toBe("builds");
    expect(activeItem(APP_NAV, rest("/projects/blog/apps/web/builds"))?.id).toBe("builds");
    expect(activeItem(APP_NAV, rest("/projects/blog/apps/web/builds/abc"))?.id).toBe("builds");
    expect(APP_NAV.some((i) => i.label === "Build logs" || i.id === "build")).toBe(false);
    expect(activeItem(APP_NAV, rest("/projects/blog/apps/web/logs"))?.id).toBe("logs");
    // a longer name is not a prefix match
    expect(
      isItemActive(
        APP_NAV.find((i) => i.id === "deployments") as (typeof APP_NAV)[number],
        "/deploymentsX",
      ),
    ).toBe(false);
    expect(activeItem(PROJECT_NAV, restOf("/projects/blog/apps/new", "/projects/blog"))).toBe(
      undefined,
    );
  });

  it("the navbar item for a path", () => {
    expect(navbarKey("/projects")).toBe("projects");
    expect(navbarKey("/projects/new")).toBe("projects");
    expect(navbarKey("/projects/blog")).toBe("apps");
    expect(navbarKey("/projects/blog/apps/web/logs")).toBe("apps");
    expect(navbarKey("/projects/blog/databases")).toBe("db");
    expect(navbarKey("/projects/blog/databases/main/tables")).toBe("db");
    expect(navbarKey("/projects/blog/backups")).toBe("backups");
    expect(navbarKey("/projects/blog/members")).toBeNull();
    expect(navbarKey("/account")).toBeNull();
    expect(navbarKey("/admin/platform")).toBe("admin-platform");
    expect(navbarKey("/admin/system-backup")).toBe("admin-backups");
    expect(navbarKey("/admin/audit")).toBe("admin-audit");
    expect(navbarKey("/admin/access")).toBe("admin-access");
  });

  it("outside a project the navbar hides Apps, Databases and Backups", () => {
    expect(navbarItems(false).map((i) => i.label)).toEqual(["Projects"]);
    expect(navbarItems(true).map((i) => i.label)).toEqual(NAVBAR.map((i) => i.label));
    expect(navbarItems(true)).toHaveLength(4);
  });

  it("platform admin tabs show only to platform admins, and only at the top level", () => {
    const adminLabels = ["Overview", "Backups", "Audit", "Access"];
    expect(navbarItems(false, false).map((i) => i.label)).toEqual(["Projects"]);
    expect(navbarItems(false).map((i) => i.label)).toEqual(["Projects"]);
    expect(navbarItems(false, true).map((i) => i.label)).toEqual(["Projects", ...adminLabels]);
    // inside a project the project tabs win, admin or not
    expect(navbarItems(true, true).map((i) => i.label)).toEqual(NAVBAR.map((i) => i.label));
    expect(ADMIN_NAVBAR.map((i) => i.path)).toEqual([
      "/admin/platform",
      "/admin/system-backup",
      "/admin/audit",
      "/admin/access",
    ]);
  });

  it("resolveDbSection and kindGuard (the redirect rules)", () => {
    expect(resolveDbSection({ kind: "postgres" })).toBe("tables");
    expect(resolveDbSection({ kind: "redis" })).toBe("keys");
    expect(resolveDbSection({ kind: "postgres", tab: "console" })).toBe("console");
    expect(resolveDbSection({ kind: "redis", tab: "console" })).toBe("keys");
    expect(resolveDbSection({ kind: "postgres", tab: "keys" })).toBe("tables");
    expect(resolveDbSection({ kind: "postgres", tab: "nope" })).toBe("tables");
    expect(resolveDbSection({ kind: "postgres", canRead: false })).toBe("metrics");
    expect(resolveDbSection({ kind: "postgres", tab: "logs", canRead: false })).toBe("logs");
    expect(kindGuard("keys", "postgres")).toBe("tables");
    expect(kindGuard("console", "redis")).toBe("keys");
    expect(kindGuard("access", "redis")).toBeNull();
  });
});

describe("sidebar collapse", () => {
  const base = { manual: false, auto: false };
  it("entering Tables collapses an open sidebar; leaving restores what it collapsed", () => {
    const in1 = enterTables(base);
    expect(collapsedOf(in1)).toBe(true);
    expect(collapsedOf(leaveTables(in1))).toBe(false);
  });
  it("a sidebar the person collapsed stays collapsed through Tables", () => {
    const manual = { manual: true, auto: false };
    const inTables = enterTables(manual);
    expect(inTables.auto).toBe(false); // the page did not collapse it, so it won't restore it
    expect(collapsedOf(leaveTables(inTables))).toBe(true);
  });
  it("a manual toggle always wins and clears the automatic collapse", () => {
    const expanded = toggle(enterTables(base)); // expand while Tables folded it
    expect(expanded).toEqual({ manual: false, auto: false });
    expect(collapsedOf(leaveTables(expanded))).toBe(false); // stays as the person left it
    expect(toggle(base)).toEqual({ manual: true, auto: false });
  });
  it("only the manual choice is stored, never an automatic collapse", () => {
    const store = new Map<string, string>();
    const ls = {
      getItem: (k: string) => store.get(k) ?? null,
      setItem: (k: string, v: string) => void store.set(k, v),
      removeItem: (k: string) => void store.delete(k),
    };
    expect(readManual(ls)).toBe(false);
    store.set(COLLAPSED_KEY, "1");
    expect(readManual(ls)).toBe(true);
    // the store module writes through localStorage only when `manual` changes
    sidebar.reset();
    sidebar.enterTables();
    expect(sidebar.get()).toEqual({ manual: false, auto: true });
    sidebar.leaveTables();
    expect(sidebar.get()).toEqual({ manual: false, auto: false });
  });
});

describe("the sidebar", () => {
  beforeEach(() => {
    pathname = "/projects/blog/apps/web/deployments";
    sidebar.reset();
  });
  const render = (access: { loading: boolean; can: (a: string) => boolean }) =>
    renderToStaticMarkup(
      createElement(
        QueryClientProvider,
        { client: new QueryClient() },
        createElement(
          Tooltip.Provider,
          null,
          createElement(Sidebar, {
            label: "Project sections",
            base: "/projects/blog",
            items: PROJECT_NAV,
            back: { href: "/projects", label: "Projects" },
            title: "Blog",
            access: { ...access, needs: () => "admin" },
          }),
        ),
      ),
    );

  it("marks the active item with aria-current and a locked one with aria-disabled", () => {
    pathname = "/projects/blog/backups";
    const out = render({ loading: false, can: (a) => a !== "member.manage" });
    expect(out).toMatch(/<a[^>]*aria-current="page"[^>]*>.*?Backups/);
    expect(out.match(/aria-current="page"/g)).toHaveLength(1);
    // Members and Audit both need member.manage
    expect(out.match(/aria-disabled="true"/g)).toHaveLength(2);
    expect(out).toContain("sb glass-side");
  });

  it("renders neutral links while the role is loading (no lock flash)", () => {
    const out = render({ loading: true, can: () => false });
    expect(out).not.toContain("aria-disabled");
  });

  it("the collapse button reports its state", () => {
    expect(render({ loading: false, can: () => true })).toContain('aria-expanded="true"');
    sidebar.reset({ manual: true, auto: false });
    const out = render({ loading: false, can: () => true });
    expect(out).toContain('aria-expanded="false"');
    expect(out).toContain('aria-label="Overview"'); // a collapsed item keeps its label
  });
});

describe("hold to confirm", () => {
  it("1.1 s, or 250 ms under reduced motion", () => {
    expect(holdMs(false)).toBe(HOLD_MS);
    expect(HOLD_MS).toBe(1100);
    expect(holdMs(true)).toBe(HOLD_MS_REDUCED);
    expect(HOLD_MS_REDUCED).toBe(250);
  });
  it("renders a fill and the label", () => {
    const out = renderToStaticMarkup(
      createElement(HoldButton, { onConfirm: () => {} }, "Delete database"),
    );
    expect(out).toContain("hold");
    expect(out).toContain("<i");
    expect(out).toContain("Delete database");
  });
});

describe("laptop-only notice", () => {
  const html = read("../src/web/index.html");
  it("is static markup outside #root, with a heading", () => {
    const root = html.indexOf('<div id="root"></div>');
    const narrow = html.indexOf('<div id="narrow">');
    expect(root).toBeGreaterThan(0);
    expect(narrow).toBeGreaterThan(root); // a sibling after, never inside, #root
    expect(html).toMatch(/<div id="narrow">[\s\S]*<h1>modulo is built for larger screens\.<\/h1>/);
    expect(html).toContain("Please open it on a laptop or desktop.");
  });
  it("shows below 1024 px by viewport width, hiding everything else on the body", () => {
    expect(html).toContain('<link rel="stylesheet" href="./styles/narrow.css" />');
    expect(html).not.toMatch(/<style\b/); // no inline style tag (headers.test.ts)
    const css = read("../src/web/styles/narrow.css");
    expect(css).toContain("@media (max-width: 1023.98px)");
    expect(css).toMatch(/body > :not\(#narrow\)\s*\{\s*display: none !important/);
    expect(css).toMatch(/#narrow\s*\{\s*display: none/); // off at 1024 px and up
    expect(css).not.toMatch(/user-?agent/i);
  });
  it("needs no style attribute, no external host and no script of its own", () => {
    const block = html.slice(
      html.indexOf("<style id="),
      html.indexOf("</div>", html.indexOf('<div id="narrow">')),
    );
    expect(block).not.toMatch(/\sstyle=/);
    expect(block.replace(/xmlns="http:\/\/www\.w3\.org\/2000\/svg"/g, "")).not.toMatch(/https?:/);
    expect(block).not.toContain("<script");
  });
});

describe("shell wiring", () => {
  it("the shell turns the backdrop on and renders the skip link, navbar, sidebar slot and main", () => {
    const shell = read("../src/web/components/AppShell.tsx");
    expect(shell).toContain('classList.add("has-backdrop")');
    expect(shell).toMatch(/href="#main"/);
    expect(shell).toContain("<Navbar />");
    expect(shell).toContain("SIDEBAR_SLOT");
    expect(shell).toContain('id="main"');
    expect(shell.indexOf("<Navbar />")).toBeLessThan(shell.indexOf("SIDEBAR_SLOT}"));
    expect(shell.indexOf("SIDEBAR_SLOT}")).toBeLessThan(shell.indexOf('id="main"'));
  });
  it("the stylesheets hold no extra blur block or shell rules", () => {
    const glass = read("../src/web/styles/glass.css");
    expect(glass).not.toContain("Legacy floating surfaces");
    expect(glass).not.toMatch(/\.top,|\.palette/);
    expect(read("../src/web/styles/components.css")).not.toMatch(/^\.(top|side|nav) \{/m);
  });
  it("glass is on the navbar, the sidebar and menus only; dialogs, toasts and tips are solid", () => {
    const glass = read("../src/web/styles/glass.css");
    const withBlur = [...glass.matchAll(/([^{}]+)\{[^{}]*backdrop-filter:\s*blur/g)].map((m) =>
      (m[1] ?? "").replace(/\s+/g, " ").trim(),
    );
    const names = withBlur.join(" ");
    expect(names).toContain(".glass-nav");
    expect(names).toContain(".glass-side");
    expect(names).toContain(".glass-pop");
    expect(names).not.toMatch(/\.(dialog|toast|tip)\b/);
  });
});
