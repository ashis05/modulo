import { Tooltip } from "radix-ui";
import { createElement } from "react";
import { renderToStaticMarkup } from "react-dom/server";
import { describe, expect, it } from "vitest";
import { checkHostname, statusFor } from "../src/web/lib/domains";
import { type DomainRow, type DomainsData, DomainsView } from "../src/web/routes/Domains";

const noop = () => {};
const rec = [
  { type: "CNAME", name: "www", value: "edge.platform.test" },
  { type: "TXT", name: "_cf-custom-hostname.www", value: "3f9a2c71-8d0e" },
];
const row = (over: Partial<DomainRow>): DomainRow => ({
  id: "d1",
  hostname: "www.example.com",
  mode: "saas",
  status: "pending",
  verificationStatus: null,
  sslStatus: null,
  records: rec,
  error: null,
  lastCheckedAt: new Date(Date.now() - 40_000),
  deadlineAt: new Date(Date.now() + 86_400_000),
  isPrimary: false,
  ...over,
});
const data = (domains: DomainRow[], over: Partial<DomainsData> = {}): DomainsData => ({
  domains,
  redirectToPrimary: true,
  accounts: [],
  used: 3,
  limit: 50,
  baseDomain: "platform.test",
  defaultHostname: "reader-app.platform.test",
  cloudflareConfigured: true,
  ...over,
});

function html(
  d: DomainsData | undefined,
  o: { admin?: boolean; loading?: boolean; error?: unknown } = {},
) {
  return renderToStaticMarkup(
    createElement(
      Tooltip.Provider,
      null,
      createElement(DomainsView, {
        data: d,
        loading: !!o.loading,
        error: o.error ?? null,
        perms: { canManage: o.admin ?? true, needs: "admin" },
        onRemove: noop,
        onCheck: noop,
      }),
    ),
  );
}

describe("Domains screen states", () => {
  it("loading shows a skeleton, not data", () => {
    const out = html(undefined, { loading: true });
    expect(out).not.toContain("reader-app.platform.test");
    expect(out).toContain('aria-label="Loading"');
  });

  it("empty: the default domain first, with an empty state and no Remove on it", () => {
    const out = html(data([]));
    expect(out).toContain("reader-app.platform.test");
    expect(out).toContain("No custom domains yet");
    expect(out).not.toContain("Remove reader-app.platform.test");
  });

  it("waiting for DNS shows each record with copy buttons and the check line", () => {
    const out = html(data([row({})]));
    expect(out).toContain("Waiting for DNS");
    expect(out).toContain("edge.platform.test");
    expect(out).not.toContain("reader-app.platform.test</span></div>");
    expect(out).toContain("_cf-custom-hostname.www");
    expect(out.match(/aria-label="Copy /g)?.length).toBe(4);
    expect(out).toContain("Checking every minute");
    expect(out).toContain("Check again");
  });

  it("failed shows Cloudflare's message and Check again", () => {
    const out = html(data([row({ status: "failed", error: "CNAME points at carol.github.io" })]));
    expect(out).toContain("Failed");
    expect(out).toContain("CNAME points at carol.github.io");
    expect(out).toContain("Check again");
  });

  it("active has no records card; removing disables Remove", () => {
    const active = html(data([row({ status: "active" })]));
    expect(active).toContain("Active");
    expect(active).not.toContain("Add these records");
    const removing = html(data([row({ status: "removing" })]));
    expect(removing).toContain("Removing");
    expect(removing).toMatch(
      /aria-label="Remove www.example.com"[^>]*disabled|disabled[^>]*aria-label="Remove www.example.com"/,
    );
  });

  it("a pending row with no records yet reads as verifying", () => {
    expect(statusFor("pending", 0).label).toBe("Verifying");
    expect(html(data([row({ records: [] })]))).toContain("Verifying");
  });

  it("no Cloudflare token: says so plainly", () => {
    const out = html(data([], { cloudflareConfigured: false }));
    expect(out).toContain("Custom domains are turned off");
    expect(out).toContain("no Cloudflare token");
  });

  it("an admin sees the usage line; a viewer sees list and records but cannot act", () => {
    const admin = html(data([row({})]));
    expect(admin).toContain("3 of 50 hostnames used");

    const viewer = html(data([row({})]), { admin: false });
    expect(viewer).toContain("www.example.com");
    expect(viewer).toContain("edge.platform.test");
    expect(viewer).not.toContain("hostnames used");
    // Remove and Check again are disabled for a viewer.
    for (const label of ['aria-label="Remove www.example.com"']) {
      const i = viewer.indexOf(label);
      expect(i).toBeGreaterThan(-1);
      expect(viewer.slice(viewer.lastIndexOf("<button", i), viewer.indexOf(">", i))).toContain(
        "disabled",
      );
    }
    const check = viewer.lastIndexOf("Check again");
    expect(viewer.slice(viewer.lastIndexOf("<button", check), check)).toContain("disabled");
  });

  it("an API error is shown, not the table", () => {
    const out = html(undefined, { error: new Error("x") });
    expect(out).toContain("load this");
  });
});

describe("hostname feedback while typing", () => {
  it("is quiet for an empty field", () => {
    expect(checkHostname("  ", "platform.test")).toEqual({
      hostname: null,
      problem: null,
      warnings: [],
    });
  });
  it("accepts a subdomain and normalizes it", () => {
    expect(checkHostname(" WWW.Example.com. ", "platform.test").hostname).toBe("www.example.com");
  });
  it("warns about a root domain but still allows it", () => {
    const r = checkHostname("example.com", "platform.test");
    expect(r.hostname).toBe("example.com");
    expect(r.warnings[0]).toContain("root domain");
  });
  it("warns about a wildcard and refuses it in this mode, without an error line", () => {
    const r = checkHostname("*.example.com", "platform.test");
    expect(r.hostname).toBeNull();
    expect(r.problem).toBeNull();
    expect(r.warnings[0]).toContain("Wildcard");
  });
  it("refuses names under the base domain and junk", () => {
    expect(checkHostname("x.platform.test", "platform.test").problem).toContain("platform.test");
    expect(checkHostname("https://a.dev", "platform.test").problem).toContain("https://");
  });
});

describe("Domains screen: primary domain and the default-address redirect", () => {
  const active = (over: Partial<DomainRow> = {}) => row({ status: "active", records: [], ...over });

  it("offers Make primary on a verified domain only, never on a waiting or failed one", () => {
    const out = html(
      data([
        active({ id: "a", hostname: "www.a.dev" }),
        row({ id: "b", hostname: "www.b.dev", status: "pending" }),
        row({ id: "c", hostname: "www.c.dev", status: "failed", records: [] }),
        active({ id: "d", hostname: "*.d.dev", mode: "account" }),
      ]),
    );
    expect(out).toContain('aria-label="Make www.a.dev the primary domain"');
    expect(out).not.toContain("Make www.b.dev");
    expect(out).not.toContain("Make www.c.dev");
    expect(out).not.toContain("Make *.d.dev");
  });

  it("shows the Primary badge, the toggle with the default host and the one-line explanation", () => {
    const out = html(data([active({ isPrimary: true })]));
    expect(out).toContain("Primary</span>");
    expect(out).toContain("Remove primary");
    expect(out).toContain("Redirect <span");
    expect(out).toContain("reader-app.platform.test</span> to the primary domain");
    expect(out).toContain(
      "Visitors to the default address are sent to your primary domain with a permanent redirect.",
    );
    expect(out).toMatch(/type="checkbox"[^>]*checked/);
    // The host comes from the data, so nothing is hard-coded to one instance.
    const other = html(
      data([active({ isPrimary: true })], { defaultHostname: "reader.apps.example.org" }),
    );
    expect(other).toContain("reader.apps.example.org</span> to the primary domain");
  });

  it("reflects the switch being off", () => {
    const out = html(data([active({ isPrimary: true })], { redirectToPrimary: false }));
    expect(out).not.toMatch(/type="checkbox"[^>]*checked/);
  });

  it("with no primary there is no toggle, only a hint", () => {
    const out = html(data([active()]));
    expect(out).not.toContain('type="checkbox"');
    expect(out).toContain("Make a verified domain primary");
    expect(out).not.toContain("Primary</span>");
  });

  it("a viewer sees the controls disabled with the reason, not hidden", () => {
    const out = html(
      data([active({ isPrimary: true }), active({ id: "z", hostname: "z.a.dev" })]),
      {
        admin: false,
      },
    );
    expect(out).toMatch(/type="checkbox"[^>]*disabled/);
    expect(out).toContain('aria-label="Make z.a.dev the primary domain"');
    expect(out).toMatch(
      /aria-label="Make z.a.dev the primary domain"[^>]*disabled|disabled[^>]*aria-label="Make z.a.dev/,
    );
  });
});
