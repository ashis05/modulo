import { IconExternalLink } from "@tabler/icons-react";
import { CopyField } from "./DnsRecords";
import { ico } from "./ui";

export const API_TOKENS_URL = "https://dash.cloudflare.com/profile/api-tokens";

// Looks like a real id but is plainly a made-up one. The form refuses it.
export const ACCOUNT_ID_EXAMPLE = "0123456789abcdef0123456789abcdef";

// The permission rows, laid out the way Cloudflare's token form has them:
// scope, permission, access. Each one is checked by the agent in cf_connect.
export const TOKEN_PERMISSIONS = [
  {
    scope: "Account",
    permission: "Cloudflare Tunnel",
    access: "Edit",
    why: "Makes the tunnel that carries your traffic to modulo.",
  },
  {
    scope: "Zone",
    permission: "DNS",
    access: "Edit",
    why: "Adds and removes the DNS record for each domain you add.",
  },
  {
    scope: "Zone",
    permission: "Zone",
    access: "Read",
    why: "Lists your zones, to match a domain to its zone.",
  },
] as const;

export const permLine = (p: (typeof TOKEN_PERMISSIONS)[number]) =>
  `${p.scope} / ${p.permission} / ${p.access}`;

export function PermissionTable() {
  return (
    <table className="permrows" aria-label="Token permissions">
      <thead>
        <tr>
          <th scope="col">Scope</th>
          <th scope="col">Permission</th>
          <th scope="col">Access</th>
        </tr>
      </thead>
      <tbody>
        {TOKEN_PERMISSIONS.map((p) => (
          <tr key={p.permission}>
            <td>{p.scope}</td>
            <td>
              <b>{p.permission}</b>
              <small className="why">{p.why}</small>
            </td>
            <td>{p.access}</td>
          </tr>
        ))}
      </tbody>
    </table>
  );
}

function CfLink({ href, children }: { href: string; children: string }) {
  return (
    <a href={href} target="_blank" rel="noreferrer" className="link">
      {children}
      <IconExternalLink {...ico} className="ico" />
    </a>
  );
}

// How to make the token and where the Account ID is. `withAccountId` is off
// for the Replace token dialog, which has no Account ID field.
export function CfTokenHelp({ withAccountId = true }: { withAccountId?: boolean }) {
  return (
    <div className="cfhelp">
      <h3>Get the API token</h3>
      <ol>
        <li>
          Open <CfLink href={API_TOKENS_URL}>Cloudflare API tokens</CfLink>. Click{" "}
          <b>Create Token</b>, then <b>Create Custom Token</b> and <b>Get started</b>. (If you see{" "}
          <b>Start from scratch</b> instead, use that.) Name it <b>modulo</b>.
        </li>
        <li>
          Add these permissions, one row each:
          <PermissionTable />
        </li>
        <li>
          Under <b>Account Resources</b>, choose <b>Include</b>, then your account. Under{" "}
          <b>Zone Resources</b>, choose <b>Include</b>, then <b>Specific zone</b>, and pick only the
          zones you want to use with modulo.
        </li>
        <li>
          Click <b>Continue to summary</b>, then <b>Create Token</b>. Copy the token right away:
          Cloudflare shows it once.
        </li>
      </ol>
      {withAccountId && (
        <>
          <h3>Find the Account ID</h3>
          <p>
            modulo needs it, because a token can't reliably tell modulo which account to use. In the{" "}
            <CfLink href="https://dash.cloudflare.com">Cloudflare dashboard</CfLink>, open Account
            home, press <b>Ctrl+K</b> (<b>Cmd+K</b> on a Mac) and choose <b>Copy account ID</b>. Or
            open <b>Workers &amp; Pages</b> and copy it from <b>Account details</b>. It is 32
            letters and digits, like this made-up one:
          </p>
          <CopyField value={ACCOUNT_ID_EXAMPLE} label="the example Account ID" />
        </>
      )}
      <h3>What modulo does with it</h3>
      <p>
        The panel encrypts the token before it is saved, and only the modulo agent can open it. It
        is never shown again, so to change it you paste a new one. To revoke it, delete the token on
        the API tokens page in Cloudflare, or click Disconnect here.
      </p>
    </div>
  );
}
