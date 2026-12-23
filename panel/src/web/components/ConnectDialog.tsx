import { IconAlertTriangle, IconKey } from "@tabler/icons-react";
import { useQueryClient } from "@tanstack/react-query";
import { useEffect, useRef, useState } from "react";
import { generatePassword, sealedCredential } from "../lib/dbcredential";
import { type AccessLevel, accessErrorMessage, dbAccessApi, dbAccessQuery } from "../lib/queries";
import { connectionString, type ToolCtx } from "./ConnectTools";
import { Modal } from "./Dialog";
import { CopyField } from "./DnsRecords";
import { Gated } from "./Gated";
import { Banner, Btn, Field, ico } from "./ui";

// "Create your login" and "Regenerate password", for desktop access.
//
// The password is made in this browser, sent only as a sealed one-way
// verifier, and shown once. It lives in this component's state and nowhere
// else: not the URL, not storage, not the query cache (the request does not
// go through TanStack mutations, whose variables are kept), and it is dropped
// when the dialog closes or unmounts.

export function ConnectDialog({
  open,
  onOpenChange,
  slug,
  db,
  kind,
  database,
  port,
  mode,
  currentAccess,
  roleName,
  canWrite,
  writeNeeds,
}: {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  slug: string;
  db: string;
  kind: "postgres" | "redis";
  database: string;
  port: number;
  mode: "create" | "regenerate";
  currentAccess?: AccessLevel;
  roleName?: string;
  canWrite: boolean;
  writeNeeds?: string;
}) {
  const qc = useQueryClient();
  const [access, setAccess] = useState<AccessLevel>(currentAccess ?? "read");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [shown, setShown] = useState<{ password: string; user: string } | null>(null);
  const [saved, setSaved] = useState(false);
  const alive = useRef(true);

  // Drop the password whenever the dialog goes away, however it goes.
  useEffect(() => {
    alive.current = true;
    return () => {
      alive.current = false;
      setShown(null);
    };
  }, []);
  useEffect(() => {
    if (!open) {
      setShown(null);
      setSaved(false);
      setError(null);
      setBusy(false);
    }
  }, [open]);

  async function create() {
    setBusy(true);
    setError(null);
    try {
      // The password never leaves this function except into `shown`.
      const password = generatePassword();
      const key = await dbAccessApi.agentKey();
      const sealed = await sealedCredential(kind, password, key.publicKey);
      await dbAccessApi.putLogin(slug, db, { access, sealed_verifier: sealed, key_id: key.keyId });
      const fresh = await qc.fetchQuery({ ...dbAccessQuery(slug, db), staleTime: 0 });
      if (!alive.current) return;
      setShown({ password, user: fresh.login?.role_name ?? roleName ?? "" });
    } catch (e) {
      if (alive.current) setError(accessErrorMessage(e));
    } finally {
      if (alive.current) setBusy(false);
    }
  }

  const regen = mode === "regenerate";
  const ctx: ToolCtx | null = shown?.user ? { kind, user: shown.user, database, port } : null;

  return (
    <Modal
      open={open}
      onOpenChange={onOpenChange}
      title={
        shown
          ? regen
            ? "Your new password"
            : "Your login is ready"
          : regen
            ? "Regenerate your password?"
            : "Create your login"
      }
      description={
        shown
          ? undefined
          : regen
            ? "A new password replaces the old one. Tools that saved the old one stop working until you update them."
            : "Your browser makes a strong random password. modulo stores only a one-way check value that the database can verify, never the password."
      }
      footer={
        shown ? (
          <>
            <label className="row sm" style={{ marginRight: "auto" }}>
              <input
                type="checkbox"
                checked={saved}
                onChange={(e) => setSaved(e.target.checked)}
                aria-label="I saved the password"
              />
              <span>I saved the password.</span>
            </label>
            <Btn kind="primary" disabled={!saved} onClick={() => onOpenChange(false)}>
              Done
            </Btn>
          </>
        ) : (
          <>
            <Btn onClick={() => onOpenChange(false)}>Cancel</Btn>
            <Btn kind="primary" icon={<IconKey {...ico} />} loading={busy} onClick={create}>
              {regen ? "Replace password and show it" : "Create login and show password"}
            </Btn>
          </>
        )
      }
    >
      {shown ? (
        <div className="stack" style={{ gap: 14 }}>
          <div className="stack" style={{ gap: 6 }}>
            <div className="label">Your password (shown once)</div>
            <div className="pwbox">
              <CopyField value={shown.password} label="the password" />
            </div>
          </div>
          {ctx && (
            <div className="stack" style={{ gap: 6 }}>
              <div className="label">Connection string, with the password (this one time)</div>
              <CopyField
                value={connectionString(ctx, shown.password)}
                label="the connection string"
              />
            </div>
          )}
          <Banner tone="run" icon={<IconAlertTriangle {...ico} />}>
            <b>Save it in your desktop tool or password manager now.</b> modulo does not keep it and
            can't show it again. If you lose it, regenerate a new one.
          </Banner>
        </div>
      ) : (
        <div className="stack" style={{ gap: 14, marginTop: 12 }}>
          <Field
            label="Access level"
            hint={
              canWrite
                ? "Read can see every row. Write acts as the app's database user and can change data."
                : "Write needs the admin role in this project."
            }
          >
            <div className="seg">
              <button
                type="button"
                aria-pressed={access === "read"}
                className={access === "read" ? "on" : undefined}
                onClick={() => setAccess("read")}
              >
                Read
              </button>
              <Gated allowed={canWrite} needs={writeNeeds}>
                <button
                  type="button"
                  aria-pressed={access === "write"}
                  className={access === "write" ? "on" : undefined}
                  disabled={!canWrite}
                  onClick={() => setAccess("write")}
                >
                  Write
                </button>
              </Gated>
            </div>
          </Field>
          {error && <Banner tone="bad">{error}</Banner>}
        </div>
      )}
    </Modal>
  );
}
