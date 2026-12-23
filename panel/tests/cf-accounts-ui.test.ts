import { Tooltip } from "radix-ui";
import { createElement } from "react";
import { renderToStaticMarkup } from "react-dom/server";
import { describe, expect, it } from "vitest";
import { permLine, TOKEN_PERMISSIONS } from "../src/web/components/CfTokenHelp";
import { type CfAccountRow, CfAccountsView } from "../src/web/routes/CfAccounts";

const noop = () => {};
const acct = (over: Partial<CfAccountRow> = {}): CfAccountRow => ({
  id: "1",
  name: "Carol's Cloudflare",
  accountIdLast4: "9f2a",
  status: "connected",
  error: null,
  tunnelName: "modulo-proj",
  zones: ["example.com", "example.io"],
  domains: [],
  ...over,
});

function html(
  accounts: CfAccountRow[] | undefined,
  o: { admin?: boolean; loading?: boolean; error?: unknown } = {},
) {
  return renderToStaticMarkup(
    createElement(
      Tooltip.Provider,
      null,
      createElement(CfAccountsView, {
        accounts,
        loading: !!o.loading,
        error: o.error ?? null,
        perms: { canManage: o.admin ?? true, needs: "admin" },
        onReplace: noop,
        onDisconnect: noop,
      }),
    ),
  );
}

describe("Cloudflare accounts screen states", () => {
  it("loading shows a skeleton", () => {
    expect(html(undefined, { loading: true })).toContain('aria-label="Loading"');
  });
  it("empty explains what to do", () => {
    expect(html([])).toContain("No Cloudflare accounts");
  });
  it("lists name, last four of the id, zones and status", () => {
    const out = html([acct()]);
    expect(out).toContain("Carol&#x27;s Cloudflare");
    expect(out).toContain("…9f2a");
    expect(out).toContain("example.com, example.io");
    expect(out).toContain("Connected");
  });
  it("shows connecting and an error with the agent's message", () => {
    expect(html([acct({ status: "connecting" })])).toContain("Connecting");
    const out = html([acct({ status: "error", error: "The token cannot manage tunnels." })]);
    expect(out).toContain("The token cannot manage tunnels.");
  });
  it("a viewer's buttons are disabled", () => {
    const out = html([acct()], { admin: false });
    expect(out).toMatch(/disabled=""[^>]*aria-label="Disconnect/);
  });
  it("names the three permissions", () => {
    expect(TOKEN_PERMISSIONS).toHaveLength(3);
    expect(TOKEN_PERMISSIONS.map(permLine)).toEqual([
      "Account / Cloudflare Tunnel / Edit",
      "Zone / DNS / Edit",
      "Zone / Zone / Read",
    ]);
  });
});
