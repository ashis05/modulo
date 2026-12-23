import { IconExternalLink } from "@tabler/icons-react";
import { type ReactNode, useState } from "react";
import { type ToolCtx, toolsFor, tunnelCommand } from "./ConnectTools";
import { CopyField } from "./DnsRecords";
import { ico } from "./ui";

// The step-by-step guide for someone who has never used cloudflared.
// Same look as CfTokenHelp: numbered steps, plain words, copy buttons.
// It only ever shows non-secret values: the password is never an
// input here, the tool fields say "the one you saved".

export const CLOUDFLARED_DOWNLOADS =
  "https://developers.cloudflare.com/cloudflare-one/networks/connectors/cloudflare-tunnel/downloads/";
export const CLOUDFLARED_TCP_DOCS =
  "https://developers.cloudflare.com/cloudflare-one/access-controls/applications/non-http/cloudflared-authentication/arbitrary-tcp/";
const GH = "https://github.com/cloudflare/cloudflared/releases/latest/download";
const MSI = `${GH}/cloudflared-windows-amd64.msi`;
const LINUX_BIN = `${GH}/cloudflared-linux-amd64`;
const LINUX_DEB = `${GH}/cloudflared-linux-amd64.deb`;
const LINUX_RPM = `${GH}/cloudflared-linux-x86_64.rpm`;
const CF_PACKAGES = "https://pkg.cloudflare.com/";

function Ext({ href, children }: { href: string; children: ReactNode }) {
  return (
    <a href={href} target="_blank" rel="noreferrer" className="link">
      {children}
      <IconExternalLink {...ico} className="ico" />
    </a>
  );
}

// One command in a box with its copy button.
function Cmd({ value, label }: { value: string; label: string }) {
  return <CopyField value={value} label={label} />;
}

type Os = "macos" | "windows" | "linux";
const OS_LABEL: Record<Os, string> = { macos: "macOS", windows: "Windows", linux: "Linux" };

function Tabs<T extends string>({
  value,
  onChange,
  items,
  label,
}: {
  value: T;
  onChange: (v: T) => void;
  items: { id: T; label: string }[];
  label: string;
}) {
  return (
    <div className="seg tool-seg" role="tablist" aria-label={label}>
      {items.map((t) => (
        <button
          key={t.id}
          type="button"
          role="tab"
          aria-selected={t.id === value}
          className={t.id === value ? "on" : undefined}
          onClick={() => onChange(t.id)}
        >
          {t.label}
        </button>
      ))}
    </div>
  );
}

function InstallSteps({ os }: { os: Os }) {
  if (os === "macos") {
    return (
      <div className="stack">
        <p>
          Open the <b>Terminal</b> app (press Cmd+Space, type Terminal, press Enter). If you use
          Homebrew, paste this and press Enter:
        </p>
        <Cmd value="brew install cloudflared" label="the macOS install command" />
        <p>
          No Homebrew? Use the download page below and pick <b>macOS</b>.
        </p>
      </div>
    );
  }
  if (os === "windows") {
    return (
      <div className="stack">
        <p>
          Download and open the installer: <Ext href={MSI}>cloudflared-windows-amd64.msi</Ext>.
          Click through it. When it finishes, <b>close and reopen</b> PowerShell (or Command Prompt)
          so it can find the new program. On a 32-bit PC, use the download page below instead.
        </p>
        <p>
          Windows doesn't update cloudflared for you. If a step stops working one day, install the
          newest one the same way.
        </p>
      </div>
    );
  }
  return (
    <div className="stack">
      <p>
        Pick one. On Debian or Ubuntu, the easy way is a package: download{" "}
        <Ext href={LINUX_DEB}>cloudflared-linux-amd64.deb</Ext> and run{" "}
        <span className="mono">sudo dpkg -i cloudflared-linux-amd64.deb</span>. On Fedora or
        similar, use <Ext href={LINUX_RPM}>the .rpm</Ext>. Cloudflare also has a package repository:{" "}
        <Ext href={CF_PACKAGES}>pkg.cloudflare.com</Ext>.
      </p>
      <p>Or install the single program file (on an ARM computer replace amd64 with arm64):</p>
      <Cmd
        value={`curl -L --output cloudflared ${LINUX_BIN} && chmod +x cloudflared && sudo mv cloudflared /usr/local/bin/`}
        label="the Linux install command"
      />
    </div>
  );
}

// One tool's fields, typed in the order the tool shows them.
function ToolView({ ctx, index }: { ctx: ToolCtx; index: number }) {
  const t = toolsFor(ctx)[index];
  if (!t) return null;
  return (
    <div className="stack" style={{ marginTop: 10 }}>
      <p>{t.intro}</p>
      {t.command && <Cmd value={t.command} label={`the ${t.name} command`} />}
      {t.fields && (
        <dl className="kv">
          {t.fields.map((f) => (
            <FieldRow key={f.label} label={f.label} value={f.value} saved={f.saved} />
          ))}
        </dl>
      )}
      {t.steps && (
        <ul>
          {t.steps.map((s) => (
            <li key={s}>{s}</li>
          ))}
        </ul>
      )}
    </div>
  );
}

function FieldRow({ label, value, saved }: { label: string; value?: string; saved?: boolean }) {
  return (
    <>
      <dt>{label}</dt>
      <dd>
        {saved || value === undefined ? (
          <span className="muted">The password you saved. modulo can't show it again.</span>
        ) : (
          <CopyField value={value} label={label} />
        )}
      </dd>
    </>
  );
}

export function DbToolsHelp({
  kind,
  email,
  gatewayHost,
  port,
  user,
  database,
  windowOpen = true,
}: {
  kind: "postgres" | "redis";
  // The user's own panel email: the only address Cloudflare will send a code to.
  email: string;
  gatewayHost: string;
  port: number;
  user: string;
  database: string;
  // False while the window is opening, failed or closed: the tunnel command is
  // then withheld (it only ends in "bad handshake").
  windowOpen?: boolean;
}) {
  const [os, setOs] = useState<Os>("macos");
  const ctx: ToolCtx = { kind, user, database, port };
  const tools = toolsFor(ctx);
  const [tool, setTool] = useState(0);
  const tunnel = tunnelCommand(gatewayHost, port);

  return (
    <div className="tutor">
      <p>
        You connect a desktop tool to this database through a small helper program called{" "}
        <b>cloudflared</b>. It makes a private door from your computer to modulo. Your tool talks to
        the door on your own computer (<span className="mono">127.0.0.1</span>), and the door
        carries everything to modulo over an encrypted connection. Follow these steps in order. They
        take about five minutes the first time.
      </p>

      <h3>1. Install cloudflared (once per computer)</h3>
      <Tabs
        label="Your computer"
        value={os}
        onChange={setOs}
        items={(Object.keys(OS_LABEL) as Os[]).map((id) => ({ id, label: OS_LABEL[id] }))}
      />
      <InstallSteps os={os} />
      <p>
        Check that it worked by running <span className="mono">cloudflared --version</span>. It
        should print a version number. Cloudflare keeps the newest instructions on its{" "}
        <Ext href={CLOUDFLARED_DOWNLOADS}>cloudflared download page</Ext>.
      </p>

      <h3>2. Create your login and save the password</h3>
      <ol>
        <li>
          On this page, press <b>Create login</b>. Choose <b>Read</b> unless you really need to
          change data.
        </li>
        <li>
          modulo shows a long password <b>one time</b>. Copy it into your password manager (or into
          your tool's saved password) before you close the box. modulo does not keep it and can't
          show it again. If you lose it, press <b>Regenerate password</b>: the new one replaces the
          old one.
        </li>
        <li>
          Your login name is <span className="mono">{user}</span>. It is yours alone, not the app's.
        </li>
      </ol>

      <h3>3. Open access</h3>
      <p>
        Your login only works while an access window is open. Pick how long (1 hour is a good start)
        and press <b>Open access</b>. Wait until the status says <b>open</b>. Note the end time.
        When it passes, your tool just says the connection was lost.
      </p>

      <h3>4. Start the tunnel and sign in</h3>
      <ol>
        <li>
          {windowOpen ? (
            <>
              In a terminal, run this command. It has the real address of this database in it:
              <Cmd value={tunnel} label="the tunnel command" />
            </>
          ) : (
            <b>Open access first (step 3). The command appears here once the window says open.</b>
          )}
        </li>
        <li>
          Your browser opens a Cloudflare page. Type this email address, <b>exactly</b>:
          <CopyField value={email} label="your email address" />
          It is the email of your modulo account. Any other address is refused.
        </li>
        <li>
          Cloudflare emails you a short <b>one-time code</b> (check spam). Type it into the browser
          page. When it says you can close the window, go back to the terminal.
        </li>
        <li>
          <b>Leave that terminal open.</b> It may print nothing, and that is fine. Closing it
          disconnects you. Cloudflare sometimes asks for a new code later, when your tool opens a
          new connection. If it does, repeat the sign-in in the browser.
        </li>
      </ol>

      <h3>5. Fill in your tool</h3>
      <Tabs
        label="Your tool"
        value={String(tool)}
        onChange={(v) => setTool(Number(v))}
        items={tools.map((t, i) => ({ id: String(i), label: t.name }))}
      />
      <ToolView ctx={ctx} index={tool} />
      <p>
        SSL is off in the tool on purpose. The short hop to <span className="mono">127.0.0.1</span>{" "}
        stays on your own computer, and the rest of the way is encrypted by Cloudflare.
      </p>

      <h3>6. Test it</h3>
      <p>
        {kind === "redis" ? (
          <>
            Press Test or Connect. In redis-cli, type <span className="mono">PING</span>: you should
            see <span className="mono">PONG</span>.
          </>
        ) : (
          <>
            Press Test or Connect. In psql, type <span className="mono">select 1;</span>: you should
            see a table with a 1.
          </>
        )}{" "}
        A green tick or a prompt means you're in.
      </p>

      <h3>Next time</h3>
      <ol>
        <li>
          Open this page and press <b>Open access</b> (your password still works).
        </li>
        <li>Run the tunnel command from step 4 and sign in with the emailed code.</li>
        <li>Connect your tool. It already has your saved settings.</li>
      </ol>
      <p>
        The tunnel command is the only thing you need to repeat. Cloudflare's own{" "}
        <Ext href={CLOUDFLARED_TCP_DOCS}>page on this</Ext> explains it too.
      </p>

      <h3>If it doesn't work</h3>
      <details>
        <summary>"websocket: bad handshake"</summary>
        <p>
          The access window isn't open, or it has ended. Check the status on this page and press{" "}
          <b>Open access</b> again, then restart the tunnel command.
        </p>
      </details>
      <details>
        <summary>"command not found" or "not recognized"</summary>
        <p>
          cloudflared isn't installed, or your terminal was open before you installed it. Close the
          terminal, open a new one, and run <span className="mono">cloudflared --version</span>.
        </p>
      </details>
      <details>
        <summary>The browser says my email isn't allowed</summary>
        <p>
          Type the email shown in step 4, exactly. Cloudflare only sends a code to that address. If
          you changed your email in modulo, reload this page to see the new one.
        </p>
      </details>
      <details>
        <summary>No email with a code arrived</summary>
        <p>Wait a minute and check spam. Then run the tunnel command again to start over.</p>
      </details>
      <details>
        <summary>"address already in use"</summary>
        <p>
          Another program uses port <span className="mono">{port}</span>. Pick a different number
          (for example {port + 1}). Use it in <b>both</b> the tunnel command and your tool's Port
          field.
        </p>
      </details>
      <details>
        <summary>The tool can't connect or times out</summary>
        <p>
          Check three things: the access window is still open on this page, the terminal with the
          tunnel is still running, and the Host in your tool is{" "}
          <span className="mono">127.0.0.1</span>, not the long Cloudflare name.
        </p>
      </details>
      <details>
        <summary>"password authentication failed" or "WRONGPASS"</summary>
        <p>
          The saved password is wrong or old. Press <b>Regenerate password</b> on this page, save
          the new one, and update it in your tool.
        </p>
      </details>
      <details>
        <summary>"connection to server was lost" in the middle of work</summary>
        <p>
          Your access window ended, or you lost access to this project. The tool can only say the
          connection was lost, it can't say why. Open a new window, then reconnect. If Cloudflare
          asks for a new code, sign in again.
        </p>
      </details>
    </div>
  );
}
