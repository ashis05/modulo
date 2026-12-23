import { readFileSync } from "node:fs";
import { join } from "node:path";
import { Tooltip } from "radix-ui";
import { createElement } from "react";
import { renderToStaticMarkup } from "react-dom/server";
import { describe, expect, it } from "vitest";
import { ApBan, ApEmpty, ApTable, ApTableSkeleton } from "../src/web/components/ApUi";
import { LogPane } from "../src/web/components/Build";
import { EnvList, type EnvRow } from "../src/web/components/EnvTable";

// The app pages. Opaque (no glass), no inline style attributes, write-only env values,
// the log and chart motion rules, and the destructive actions.

const web = join(__dirname, "../src/web");
const read = (f: string) => readFileSync(join(web, f), "utf8");
const OWNED = [
  "routes/AppDetail.tsx",
  "routes/Deployments.tsx",
  "routes/DeploymentDetail.tsx",
  "routes/BuildDetail.tsx",
  "routes/Builds.tsx",
  "routes/AppLogs.tsx",
  "routes/AppMetrics.tsx",
  "routes/AppEnv.tsx",
  "routes/Domains.tsx",
  "routes/AppSettings.tsx",
  "components/ApUi.tsx",
  "components/Build.tsx",
  "components/Deployment.tsx",
  "components/EnvTable.tsx",
  "components/DnsRecords.tsx",
  "components/obs/CrashList.tsx",
  "components/obs/HistoryLogs.tsx",
  "components/obs/LiveLogs.tsx",
  "components/obs/LogList.tsx",
  "components/obs/LogsPanel.tsx",
  "components/obs/MetricChart.tsx",
  "components/obs/MetricStats.tsx",
  "components/obs/MetricsPanel.tsx",
];

const html = (el: Parameters<typeof renderToStaticMarkup>[0]) =>
  renderToStaticMarkup(createElement(Tooltip.Provider, null, el));

describe("environment is write-only", () => {
  // A row as the API sends it has no value. Even if one slipped in, the list must not draw it.
  const row = {
    key: "STRIPE_KEY",
    scope: "app",
    updatedAt: new Date(Date.now() - 3_600_000).toISOString(),
    updatedBy: "alex",
    value: "sk_live_hunter2-SECRET",
    sealed: "AGE-SECRET-SEALED",
  } as unknown as EnvRow;

  const out = html(
    createElement(EnvList, {
      rows: [row],
      canEdit: true,
      onReplace: () => {},
      onDelete: () => {},
    }),
  );

  it("lists the key and a mask, never a value", () => {
    expect(out).toContain("STRIPE_KEY");
    expect(out).toContain("•••••");
    expect(out).not.toContain("hunter2");
    expect(out).not.toContain("SECRET");
    expect(out).not.toContain("<input");
    expect(out).not.toContain("<textarea");
    expect(out).not.toMatch(/reveal|show value|copy value/i);
  });

  it("offers replace and delete, labelled by key", () => {
    expect(out).toContain('aria-label="Replace STRIPE_KEY"');
    expect(out).toContain('aria-label="Delete STRIPE_KEY"');
  });

  it("the page code has no path that reads a value back", () => {
    const src = `${read("components/EnvTable.tsx")}\n${read("routes/AppEnv.tsx")}`;
    // the only `value` the browser holds is what the user typed into the dialog
    expect(src).not.toMatch(/\br\.value\b|\.vars\[[^\]]*\]\.value|row\.value/);
    expect(src).not.toMatch(/defaultValue/);
  });

  it("the delete confirmation is a hold, not a click", () => {
    expect(read("components/EnvTable.tsx")).toMatch(/<HoldButton[\s\S]*Hold to delete/);
  });
});

describe("opaque, no inline styles", () => {
  it("no owned file sets a style attribute", () => {
    const bad = OWNED.filter((f) => /\bstyle=/.test(read(f)));
    expect(bad).toEqual([]);
  });

  it("the shared blocks render without style attributes", () => {
    // the components type `children` as required, so tests pass it as a prop
    const out = [
      html(createElement(ApTableSkeleton, { cols: ["A", { h: "", cls: "r" }] })),
      // biome-ignore lint/correctness/noChildrenProp: required prop, see above
      html(createElement(ApTable, { cols: ["A"], label: "x", children: createElement("tr") })),
      // biome-ignore lint/correctness/noChildrenProp: required prop, see above
      html(createElement(ApBan, { tone: "warn", children: "hello" })),
      // biome-ignore lint/correctness/noChildrenProp: required prop, see above
      html(createElement(ApEmpty, { title: "None", children: "yet" })),
    ].join("");
    expect(out).not.toContain("style=");
    expect(out).toContain('class="ap-panel"');
    expect(out).toContain("ap-ban warn");
  });

  it("app-pages.css and obs.css never blur", () => {
    for (const f of ["styles/app-pages.css", "styles/obs.css"]) {
      expect(read(f), f).not.toMatch(/backdrop-filter|glass/);
    }
  });
});

describe("build and deploy log", () => {
  const lines = [
    { seq: 0, ts: "2026-12-15T10:00:00Z", line: "#1 [internal] load build definition" },
    { seq: 1, ts: "2026-12-15T10:00:01Z", line: "<script>alert(1)</script>" },
    { seq: 2, ts: "2026-12-15T10:00:02Z", line: "Log truncated after 5000 lines" },
  ];
  const out = html(
    createElement(LogPane, {
      label: "Build log",
      lines,
      ended: { status: "failed", error: "exit 1" },
      failed: false,
      markIf: /^Log truncated after/,
      endText: (e: { status: string }) => `Build finished: ${e.status}`,
    }),
  );

  it("renders as text on the opaque well, numbered", () => {
    expect(out).toContain('role="log"');
    expect(out).toContain("ap-log");
    expect(out).toContain("&lt;script&gt;");
    expect(out).not.toContain("<script>");
    expect(out).toContain("3 lines");
  });

  it("marks the truncation notice and the end", () => {
    expect(out).toContain("ap-ll mark");
    expect(out).toContain("Build finished: failed");
  });

  it("is mono on --bg-0 with no glass", () => {
    const css = read("styles/app-pages.css");
    const well = css.match(/\.ap-log \{[^}]*\}/)?.[0] ?? "";
    expect(well).toContain("var(--bg-0)");
    expect(well).toContain("var(--font-mono)");
  });
});

describe("motion", () => {
  const obs = read("styles/obs.css");

  it("new live lines fade in over 120 ms, only without reduced motion", () => {
    const m = obs.match(
      /@media \(prefers-reduced-motion: no-preference\) \{\s*\.ol \.l\.new \{[^}]*\}/,
    );
    expect(m?.[0]).toContain("120ms");
    expect(read("components/obs/LiveLogs.tsx")).toMatch(/\bfade\b/);
    expect(read("components/obs/LogList.tsx")).toMatch(/"new"/);
  });

  it("the chart stroke is revealed once (1 s, --ease-draw) and data updates tween", () => {
    expect(obs).toMatch(/\.mc-svg\.go \{[^}]*clip-path: inset\(-2px\);[^}]*1s var\(--ease-draw\)/);
    expect(obs).toMatch(/\.mc-line \{[^}]*transition: d /);
    const chart = read("components/obs/MetricChart.tsx");
    // the reveal state is set once and never reset, and strokes keep a stable key
    expect(chart).toContain("setDrawn(true)");
    expect(chart).not.toContain("setDrawn(false)");
    expect(chart).toMatch(/style\.setProperty\("d"/);
  });
});

describe("settings destructive actions", () => {
  const src = read("routes/AppSettings.tsx");

  it("delete keeps the typed name the API requires and adds a hold", () => {
    expect(src).toContain("confirm: typed");
    expect(src).toContain("disabled={typed !== app");
    expect(src).toMatch(/<HoldButton[\s\S]*Hold to delete app/);
  });

  it("has no sections for things the platform cannot do", () => {
    // no Stop, no Move to another project, no deploy-on-push toggle: no API, so nothing to render
    expect(src).not.toMatch(/Stop app|Move to another project|Deploy on push/);
  });
});

describe("build and deployment rows open the build logs", () => {
  const css = read("styles/app-pages.css");
  it("the builds list row links to /builds/$id with the build's own id", () => {
    const src = read("routes/AppDetail.tsx");
    expect(src).toContain('className="row-go"');
    expect(src).toMatch(
      /to="\/projects\/\$slug\/apps\/\$app\/builds\/\$id"\s+params=\{\{ slug, app, id: b\.id \}\}\s+className="sha row-link"/,
    );
  });
  it("the deployments row links to the build behind it, and the sha keeps the deployment page", () => {
    const src = read("routes/Deployments.tsx");
    expect(src).toContain('className="row-go"');
    expect(src).toMatch(
      /to="\/projects\/\$slug\/apps\/\$app\/builds\/\$id"\s+params=\{\{ slug, app, id: d\.buildId \}\}\s+className="row-link"/,
    );
    expect(src).toContain('to="/projects/$slug/apps/$app/deployments/$id"');
  });
  it("the link covers the row, buttons and other links stay above it, focus shows a ring", () => {
    expect(css).toMatch(/\.row-link::after\s*\{[^}]*inset: 0/);
    expect(css).toMatch(/tr\.row-go td button[^{]*\{[^}]*z-index: 1/);
    expect(css).toMatch(/tr\.row-go:has\(\.row-link:focus-visible\)\s*\{[^}]*outline: 2px/);
  });
});
