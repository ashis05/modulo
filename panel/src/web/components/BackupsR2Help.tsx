import { IconExternalLink } from "@tabler/icons-react";
import { ico } from "./ui";

export const R2_DASHBOARD = "https://dash.cloudflare.com/?to=/:account/r2/overview";
export const R2_DOCS = "https://developers.cloudflare.com/r2/api/tokens/";

// What goes in each field of the backup target form, in the form's own words.
// The test pins these labels to the ones the forms really have.
export const R2_FIELD_MAP = [
  {
    field: "Endpoint",
    value: "https://<ACCOUNT_ID>.r2.cloudflarestorage.com",
    note: "EU jurisdiction bucket: https://<ACCOUNT_ID>.eu.r2.cloudflarestorage.com",
  },
  { field: "Bucket", value: "the bucket name", note: "Exactly as it shows in R2." },
  {
    field: "Folder prefix (optional)",
    value: "modulo/",
    note: "Leave the default, or use a folder per project when several projects share one bucket.",
  },
  { field: "Access key id", value: "Access Key ID", note: "From the API token page." },
  {
    field: "Secret access key",
    value: "Secret Access Key",
    note: "Shown once by Cloudflare. Write-only here.",
  },
] as const;

function Ext({ href, children }: { href: string; children: string }) {
  return (
    <a href={href} target="_blank" rel="noreferrer" className="link">
      {children}
      <IconExternalLink {...ico} className="ico" />
    </a>
  );
}

// A collapsible guide next to the target form: how to get an R2 bucket and an
// API token, and which value goes in which field. It never takes a secret.
export function BackupsR2Help() {
  return (
    <details className="card" aria-label="How to connect Cloudflare R2">
      <summary className="card-h">
        <h3>How to connect Cloudflare R2</h3>
      </summary>
      <div className="card-b">
        <div className="cfhelp">
          <h3>1. Make a bucket</h3>
          <p>
            In the <Ext href={R2_DASHBOARD}>Cloudflare dashboard</Ext> open <b>R2 Object Storage</b>
            , click <b>Create bucket</b>, give it a name and leave the location on <b>Automatic</b>.
            Use one bucket per project, or one shared bucket where each project gets its own{" "}
            <b>Folder prefix</b>.
          </p>
          <h3>2. Find your Account ID</h3>
          <p>
            On the R2 overview page, look at <b>Account details</b> on the right side and copy the
            Account ID. The Endpoint is built from it.
          </p>
          <h3>3. Create an API token</h3>
          <ol>
            <li>
              On the R2 overview page open <b>Manage R2 API Tokens</b> (or <b>API</b> then{" "}
              <b>Manage API tokens</b>), then <b>Create API token</b>.
            </li>
            <li>
              Permission: <b>Object Read &amp; Write</b>. Scope it to <b>this bucket only</b>.
            </li>
            <li>
              Create it and copy the <b>Access Key ID</b> and the <b>Secret Access Key</b> right
              away: Cloudflare shows them once.
            </li>
          </ol>
          <h3>4. Fill in the form</h3>
          <table className="permrows" aria-label="Where each R2 value goes">
            <thead>
              <tr>
                <th scope="col">Form field</th>
                <th scope="col">Value</th>
              </tr>
            </thead>
            <tbody>
              {R2_FIELD_MAP.map((r) => (
                <tr key={r.field}>
                  <td>
                    <b>{r.field}</b>
                  </td>
                  <td>
                    <code>{r.value}</code>
                    <small className="why">{r.note}</small>
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
          <p>
            There is no Region field: modulo talks to R2 with the region <code>auto</code>.
          </p>
          <h3>Good to know</h3>
          <ul>
            <li>
              The Secret access key is write-only. It is encrypted in your browser for the agent,
              and nobody can read it back, not even you. To change it, enter it again.
            </li>
            <li>
              Backups are encrypted with your public key. If you lose the matching private key,
              every backup made with it is lost for good, and modulo cannot recover it. Keep it
              somewhere safe and apart from this account.
            </li>
          </ul>
          <p>
            More in <Ext href={R2_DOCS}>Cloudflare's R2 token docs</Ext>.
          </p>
        </div>
      </div>
    </details>
  );
}
