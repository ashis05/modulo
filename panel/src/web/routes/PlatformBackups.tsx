import {
  IconAlertTriangle,
  IconCheck,
  IconDatabaseExport,
  IconKey,
  IconPlayerPlay,
  IconPlugConnected,
} from "@tabler/icons-react";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { type MutableRefObject, useEffect, useReducer, useRef, useState } from "react";
import { BackupsR2Help } from "../components/BackupsR2Help";
import { Modal } from "../components/Dialog";
import { useToast } from "../components/Toast";
import {
  Banner,
  Btn,
  Empty,
  ErrorBanner,
  Field,
  ico,
  PageHeader,
  Rise,
  Table,
  Tag,
  TextInput,
  Time,
} from "../components/ui";
import {
  type AgeKeyPair,
  generateAgeKey,
  isAgeRecipient,
  KEY_CONFIRM_CHARS,
  lastChars,
} from "../lib/agekey";
import { sealCredentials, testErrorText } from "../lib/backups";
import { errorMessage } from "../lib/errors";
import { fmtBytes } from "../lib/obs";
import {
  objectName,
  runErrorText,
  type SystemBackup,
  systemBackupApi,
  systemBackupQuery,
  systemLostKeyWarning,
} from "../lib/systemBackup";
import { useTitle } from "../lib/title";
import { GeneratedKey } from "./ProjectBackups";

type Configured = Extract<SystemBackup, { configured: true }>;

// Backup of Modulo's own state. Platform admins only: the router
// wraps this in PlatformAdminOnly and every API route checks it again.
export function PlatformBackups() {
  useTitle("System backup");
  const q = useQuery(systemBackupQuery());
  if (q.isPending) return <PageHeader title="System backup" sub="Platform admin" />;
  if (q.isError) {
    return (
      <>
        <PageHeader title="System backup" sub="Platform admin" />
        <ErrorBanner error={q.error} retry={() => void q.refetch()} />
      </>
    );
  }
  const data = q.data;
  const cfg = data.configured ? data : undefined;
  return (
    <div className="pg">
      <PageHeader label="platform · your own bucket" title="System backup" sub="Platform admin" />
      <Rise i={1}>{cfg ? <Status cfg={cfg} /> : <Intro />}</Rise>
      <Rise i={2}>
        <Settings cfg={cfg} />
      </Rise>
      {cfg && cfg.backups.length > 0 && (
        <Rise i={3}>
          <List cfg={cfg} />
        </Rise>
      )}
    </div>
  );
}

function Intro() {
  return (
    <Empty icon={<IconDatabaseExport {...ico} className="ico lg" />} title="System backup is off">
      modulo can back up its own state (its database, the agent's keys and the route files) to your
      bucket, every day at 22:30 UTC. It is encrypted to two keys that only you hold. Without it, a
      lost disk means a lost platform. Fill in the form below to turn it on.
    </Empty>
  );
}

// ---- what is going on -------------------------------------------------------

function Status({ cfg }: { cfg: Configured }) {
  const qc = useQueryClient();
  const toast = useToast();
  const refresh = () => qc.invalidateQueries({ queryKey: ["admin", "system-backup"] });
  const test = useMutation({
    mutationFn: () => systemBackupApi.test(),
    onSuccess: async () => {
      toast("Testing the connection");
      await refresh();
    },
  });
  const run = useMutation({
    mutationFn: () => systemBackupApi.run(),
    onSuccess: async (r) => {
      toast(r.queued ? "Backup queued" : "A backup is already running");
      await refresh();
    },
  });
  const t = cfg.test;
  return (
    <div className="card" style={{ marginBottom: 12 }}>
      <div className="card-h">
        <h3>System backup</h3>
        {cfg.enabled ? <Tag tone="accent">On</Tag> : <Tag>Paused</Tag>}
      </div>
      <div className="card-b stack" style={{ gap: 12 }}>
        <div className="row" style={{ flexWrap: "wrap", gap: 16 }}>
          <span className="sm">
            Database key <b className="mono">{cfg.fingerprintDb}</b>
          </span>
          <span className="sm">
            Keys key <b className="mono">{cfg.fingerprintKeys}</b>
          </span>
          <span className="sm muted mono" title="bucket and folder">
            {cfg.bucket}/{cfg.prefix}system/
          </span>
        </div>
        {cfg.sameKey && (
          <Banner tone="bad" icon={<IconAlertTriangle {...ico} />}>
            Both objects use the <b>same key</b>. Anyone who gets that one key and the bucket can
            read the database <i>and</i> the agent's sealing key, which opens every sealed secret.
            Use two keys and keep them in different places.
          </Banner>
        )}
        {cfg.testing ? (
          <Banner tone="run">Testing the connection…</Banner>
        ) : t.ok === true ? (
          <Banner tone="ok" icon={<IconCheck {...ico} />}>
            <b>The connection works.</b> Tested{" "}
            {t.testedAt ? <Time iso={t.testedAt} /> : "just now"}.
          </Banner>
        ) : t.ok === false ? (
          <Banner tone="bad" icon={<IconAlertTriangle {...ico} />}>
            <b>The last test failed.</b> {testErrorText(t.errorCode)} Scheduled backups wait until a
            test passes.
          </Banner>
        ) : (
          <Banner tone="info">
            Not tested yet. Backups don't run until the connection test passes.
          </Banner>
        )}
        {cfg.running && <Banner tone="run">A backup is running…</Banner>}
        {(test.error || run.error) && (
          <p className="sm" role="alert" style={{ color: "var(--bad)" }}>
            {errorMessage(test.error ?? run.error)}
          </p>
        )}
        <div className="row" style={{ gap: 8, flexWrap: "wrap" }}>
          <Btn
            icon={<IconPlugConnected {...ico} />}
            loading={test.isPending || cfg.testing}
            onClick={() => test.mutate()}
          >
            Test connection
          </Btn>
          <Btn
            kind="primary"
            icon={<IconPlayerPlay {...ico} />}
            loading={run.isPending || cfg.running}
            disabled={t.ok !== true}
            onClick={() => run.mutate()}
          >
            Back up now
          </Btn>
        </div>
        <Banner tone="bad" icon={<IconAlertTriangle {...ico} />}>
          {systemLostKeyWarning(cfg.fingerprintDb, cfg.fingerprintKeys, cfg.sameKey)}
        </Banner>
        <p className="muted sm">
          The install files (<span className="mono">.env</span>, the compose file, the tunnel token)
          are not in this backup: the agent can't read them. Run{" "}
          <span className="mono">scripts/system-install-bundle.sh</span> on the server after any
          change to them. The recovery steps are in <span className="mono">docs/RECOVERY.md</span>.
        </p>
      </div>
    </div>
  );
}

// ---- the list ---------------------------------------------------------------

function List({ cfg }: { cfg: Configured }) {
  return (
    <div className="card" style={{ marginTop: 12 }}>
      <div className="card-h">
        <h3>Recent backups</h3>
      </div>
      <div className="card-b">
        <Table
          label="System backups"
          stack
          cols={["Object", "When", "Kind", "Result", { h: "Size", cls: "num" }]}
        >
          {cfg.backups.map((b) => (
            <tr key={b.id}>
              <td>{objectName(b.kind)}</td>
              <td>
                <Time iso={b.createdAt} />
              </td>
              <td>{b.scheduleKind}</td>
              <td>
                {b.status === "done" ? (
                  <Tag tone="accent">done</Tag>
                ) : b.status === "failed" ? (
                  <span title={runErrorText(b.errorCode)}>
                    <Tag tone="bad">failed</Tag>{" "}
                    <span className="sm">{runErrorText(b.errorCode)}</span>
                  </span>
                ) : (
                  <Tag>{b.status}</Tag>
                )}
              </td>
              <td className="num">{b.sizeBytes != null ? fmtBytes(b.sizeBytes) : ""}</td>
            </tr>
          ))}
        </Table>
      </div>
    </div>
  );
}

// ---- one of the two keys ----------------------------------------------------

type KeyMode = "keep" | "generate" | "paste" | null;

// What the form needs to know about one key. The private half of a generated key
// lives in a ref of the page and nowhere else: not in state, the query cache,
// storage, a URL or the server. It is dropped when the page goes away.
type KeySlot = {
  mode: KeyMode;
  pair: AgeKeyPair | null;
  saved: boolean;
  pasted: string;
  pastedOk: boolean | null;
};
const emptySlot = (existing: boolean): KeySlot => ({
  mode: existing ? "keep" : null,
  pair: null,
  saved: false,
  pasted: "",
  pastedOk: null,
});

function slotRecipient(s: KeySlot, saved: string | undefined): string | undefined {
  if (s.mode === "keep") return saved;
  if (s.mode === "generate") return s.pair?.recipient;
  if (s.mode === "paste" && s.pastedOk) return s.pasted.trim();
  return undefined;
}
const slotReady = (s: KeySlot) =>
  s.mode === "keep" ||
  (s.mode === "generate" && !!s.pair && s.saved) ||
  (s.mode === "paste" && s.pastedOk === true);
const slotIsNew = (s: KeySlot) => s.mode === "generate" || s.mode === "paste";

function KeyPicker({
  name,
  hint,
  slotKey,
  slot,
  savedRecipient,
  savedFingerprint,
  redraw,
}: {
  name: string;
  hint: string;
  slotKey: string;
  slot: MutableRefObject<KeySlot>;
  savedRecipient?: string;
  savedFingerprint?: string;
  redraw: () => void;
}) {
  const s = slot.current;
  const existing = !!savedRecipient;
  const [error, setError] = useState<string | null>(null);
  const set = (patch: Partial<KeySlot>) => {
    slot.current = { ...slot.current, ...patch };
    redraw();
  };
  async function make() {
    setError(null);
    try {
      set({ pair: await generateAgeKey(), saved: false, mode: "generate" });
    } catch {
      setError(
        "This browser couldn't make a key. Use a current browser, or paste a key you made with age-keygen.",
      );
    }
  }
  async function checkPasted(v: string) {
    set({ pasted: v, pastedOk: null });
    const t = v.trim();
    const ok = t === "" ? null : await isAgeRecipient(t);
    if (slot.current.pasted === v) set({ pastedOk: ok });
  }
  return (
    <fieldset className="stack" style={{ gap: 10, border: 0, padding: 0, margin: 0 }}>
      <legend className="sm" style={{ marginBottom: 6, fontWeight: 500 }}>
        {name}
      </legend>
      <p className="muted sm">{hint}</p>
      {existing && s.mode === "keep" && (
        <p className="sm">
          Currently the key with fingerprint <b className="mono">{savedFingerprint}</b>. Older
          backups need the private key that matches it.
        </p>
      )}
      {s.mode === "generate" && s.pair && (
        <GeneratedKey
          slug={slotKey}
          pair={s.pair}
          saved={s.saved}
          onSaved={(v) => set({ saved: v })}
        />
      )}
      {s.mode === "paste" && (
        <Field
          label="Public key"
          hint={
            s.pastedOk === false
              ? "That isn't a valid age public key."
              : "It starts with age1. Make one with age-keygen, and keep the private key to yourself."
          }
          error={s.pastedOk === false}
        >
          <TextInput
            mono
            placeholder="age1…"
            value={s.pasted}
            maxLength={100}
            error={s.pastedOk === false}
            onChange={(e) => void checkPasted(e.target.value)}
          />
        </Field>
      )}
      {error && (
        <p className="sm" role="alert" style={{ color: "var(--bad)" }}>
          {error}
        </p>
      )}
      {s.mode !== "generate" && (
        <div className="row" style={{ gap: 8, flexWrap: "wrap" }}>
          <Btn icon={<IconKey {...ico} />} onClick={() => void make()} type="button">
            {existing ? "Replace with a new key pair" : "Generate a key pair here"}
          </Btn>
          {s.mode !== "paste" && (
            <Btn kind="ghost" type="button" onClick={() => set({ mode: "paste" })}>
              I already have a key
            </Btn>
          )}
          {existing && s.mode === "paste" && (
            <Btn kind="ghost" type="button" onClick={() => set({ mode: "keep" })}>
              Keep the current key
            </Btn>
          )}
        </div>
      )}
      {s.mode === "generate" && existing && (
        <Btn
          kind="ghost"
          type="button"
          onClick={() => set({ mode: "keep", pair: null, saved: false })}
        >
          Keep the current key
        </Btn>
      )}
    </fieldset>
  );
}

// ---- the form ---------------------------------------------------------------

function Settings({ cfg }: { cfg?: Configured }) {
  const qc = useQueryClient();
  const toast = useToast();
  const existing = !!cfg;

  const [endpoint, setEndpoint] = useState("");
  const [bucket, setBucket] = useState("");
  const [prefix, setPrefix] = useState("");
  const [accessKey, setAccessKey] = useState("");
  const [secretKey, setSecretKey] = useState("");
  const [enabled, setEnabled] = useState(true);
  const [confirmOpen, setConfirmOpen] = useState(false);
  const [retypeDb, setRetypeDb] = useState("");
  const [retypeKeys, setRetypeKeys] = useState("");
  const [, redraw] = useReducer((n: number) => n + 1, 0);

  const dbSlot = useRef<KeySlot>(emptySlot(existing));
  const keysSlot = useRef<KeySlot>(emptySlot(existing));
  useEffect(
    () => () => {
      dbSlot.current = emptySlot(false);
      keysSlot.current = emptySlot(false);
    },
    [],
  );

  // Fill the form from the saved settings, once per saved version.
  const version = cfg?.updatedAt;
  // biome-ignore lint/correctness/useExhaustiveDependencies: refill only when the saved version changes
  useEffect(() => {
    if (!cfg) return;
    setEndpoint(cfg.endpoint);
    setBucket(cfg.bucket);
    setPrefix(cfg.prefix);
    setEnabled(cfg.enabled);
    if (!dbSlot.current.mode) dbSlot.current = emptySlot(true);
    if (!keysSlot.current.mode) keysSlot.current = emptySlot(true);
    redraw();
  }, [version]);

  const endpointChanged = !existing || endpoint.trim() !== cfg?.endpoint;
  const haveCreds = accessKey.trim() !== "" && secretKey !== "";
  const credsOk = endpointChanged
    ? haveCreds
    : accessKey.trim() === "" && secretKey === ""
      ? true
      : haveCreds;

  const recipDb = slotRecipient(dbSlot.current, cfg?.ageRecipientDb);
  const recipKeys = slotRecipient(keysSlot.current, cfg?.ageRecipientKeys);
  const same = !!recipDb && recipDb === recipKeys;
  const keysOk = slotReady(dbSlot.current) && slotReady(keysSlot.current);
  const newKey = slotIsNew(dbSlot.current) || slotIsNew(keysSlot.current);
  const canSave =
    endpoint.trim() !== "" && bucket.trim() !== "" && credsOk && keysOk && !!recipDb && !!recipKeys;

  const save = useMutation({
    mutationFn: async () => {
      const creds = haveCreds ? await sealCredentials(accessKey.trim(), secretKey) : undefined;
      return systemBackupApi.put({
        endpoint: endpoint.trim(),
        bucket: bucket.trim(),
        prefix: prefix.trim() || undefined,
        enabled,
        ageRecipientDb: recipDb ?? "",
        ageRecipientKeys: recipKeys ?? "",
        credentials: creds,
      });
    },
    onSuccess: async () => {
      // Whatever was typed is gone as soon as it is saved, the keys included.
      setAccessKey("");
      setSecretKey("");
      dbSlot.current = emptySlot(true);
      keysSlot.current = emptySlot(true);
      setRetypeDb("");
      setRetypeKeys("");
      setConfirmOpen(false);
      toast(newKey ? "System backup saved with a new key" : "System backup saved");
      await qc.invalidateQueries({ queryKey: ["admin", "system-backup"] });
    },
  });

  function submit() {
    if (!canSave) return;
    if (newKey || same) {
      setRetypeDb("");
      setRetypeKeys("");
      save.reset();
      setConfirmOpen(true);
    } else {
      save.mutate();
    }
  }

  const retypeOk = (s: KeySlot, typed: string) =>
    s.mode !== "generate" || (!!s.pair && typed.trim() === lastChars(s.pair.privateKey));
  const confirmOk = retypeOk(dbSlot.current, retypeDb) && retypeOk(keysSlot.current, retypeKeys);
  const fpDb = cfg?.fingerprintDb ?? "(new)";
  const fpKeys = cfg?.fingerprintKeys ?? "(new)";

  return (
    <>
      <BackupsR2Help />
      <form
        className="card"
        autoComplete="off"
        onSubmit={(e) => {
          e.preventDefault();
          submit();
        }}
      >
        <div className="card-h">
          <h3>{existing ? "Settings" : "Connect your bucket"}</h3>
        </div>
        <div className="card-b stack" style={{ gap: 16, maxWidth: 640 }}>
          <Field
            label="Endpoint"
            hint="The https address of your bucket's S3 API. Cloudflare R2: https://<account-id>.r2.cloudflarestorage.com"
          >
            <TextInput
              mono
              placeholder="https://<account-id>.r2.cloudflarestorage.com"
              value={endpoint}
              maxLength={300}
              onChange={(e) => setEndpoint(e.target.value)}
            />
          </Field>
          <Field label="Bucket">
            <TextInput
              mono
              value={bucket}
              maxLength={80}
              onChange={(e) => setBucket(e.target.value)}
            />
          </Field>
          <Field
            label="Folder prefix (optional)"
            hint="Objects go under <prefix>system/. Default: modulo/"
          >
            <TextInput
              mono
              placeholder="modulo/"
              value={prefix}
              maxLength={128}
              onChange={(e) => setPrefix(e.target.value)}
            />
          </Field>
          <Field
            label="Access key id"
            hint={endpointChanged ? undefined : "Leave both blank to keep the saved ones."}
          >
            <TextInput
              mono
              value={accessKey}
              autoComplete="off"
              maxLength={256}
              onChange={(e) => setAccessKey(e.target.value)}
            />
          </Field>
          <Field
            label="Secret access key"
            hint="Sealed in your browser to the agent's key. Nobody can read it back, not even you: to change it, enter it again."
          >
            <TextInput
              mono
              type="password"
              value={secretKey}
              autoComplete="new-password"
              maxLength={512}
              onChange={(e) => setSecretKey(e.target.value)}
            />
          </Field>
          <label className="row" style={{ gap: 8 }}>
            <input
              type="checkbox"
              checked={enabled}
              onChange={(e) => setEnabled(e.target.checked)}
            />
            <span>Back up every day at 22:30 UTC (once the connection test passes)</span>
          </label>

          <KeyPicker
            name="Database key"
            slotKey="system-db"
            hint="Encrypts the database dump and the route files."
            slot={dbSlot}
            savedRecipient={cfg?.ageRecipientDb}
            savedFingerprint={cfg?.fingerprintDb}
            redraw={redraw}
          />
          <KeyPicker
            name="Keys key"
            slotKey="system-keys"
            hint="Encrypts the key bundle: the agent's sealing key and its secret files. Make this a different key from the database key, and store it somewhere else."
            slot={keysSlot}
            savedRecipient={cfg?.ageRecipientKeys}
            savedFingerprint={cfg?.fingerprintKeys}
            redraw={redraw}
          />
          {same && (
            <Banner tone="bad" icon={<IconAlertTriangle {...ico} />}>
              Both keys are the <b>same key</b>. One stolen key would open the database and the
              sealing key together. You can still save, but two keys is the point of this design.
            </Banner>
          )}
          <Banner tone="bad" icon={<IconAlertTriangle {...ico} />}>
            {systemLostKeyWarning(fpDb, fpKeys, same)}
          </Banner>

          {save.error && !confirmOpen && (
            <p className="sm" role="alert" style={{ color: "var(--bad)" }}>
              {errorMessage(save.error)}
            </p>
          )}
          <div className="row" style={{ gap: 8, flexWrap: "wrap" }}>
            <Btn
              type="submit"
              kind="primary"
              loading={save.isPending && !confirmOpen}
              disabled={!canSave}
            >
              {existing ? "Save settings" : "Save and connect"}
            </Btn>
          </div>
        </div>
      </form>

      <Modal
        open={confirmOpen}
        onOpenChange={setConfirmOpen}
        title="Save with these keys?"
        description={systemLostKeyWarning(fpDb, fpKeys, same)}
        footer={
          <>
            <Btn onClick={() => setConfirmOpen(false)}>Cancel</Btn>
            <Btn
              kind="primary"
              loading={save.isPending}
              disabled={!confirmOk}
              onClick={() => save.mutate()}
            >
              Save settings
            </Btn>
          </>
        }
      >
        <div className="stack" style={{ gap: 12 }}>
          {dbSlot.current.mode === "generate" && (
            <Field
              label={`Database key: type the last ${KEY_CONFIRM_CHARS} characters of its private key`}
            >
              <TextInput
                mono
                value={retypeDb}
                autoComplete="off"
                spellCheck={false}
                maxLength={KEY_CONFIRM_CHARS + 4}
                onChange={(e) => setRetypeDb(e.target.value)}
              />
            </Field>
          )}
          {keysSlot.current.mode === "generate" && (
            <Field
              label={`Keys key: type the last ${KEY_CONFIRM_CHARS} characters of its private key`}
            >
              <TextInput
                mono
                value={retypeKeys}
                autoComplete="off"
                spellCheck={false}
                maxLength={KEY_CONFIRM_CHARS + 4}
                onChange={(e) => setRetypeKeys(e.target.value)}
              />
            </Field>
          )}
          {(dbSlot.current.mode === "paste" || keysSlot.current.mode === "paste") && (
            <p className="sm">
              You are using a public key you made yourself. Check that you still have its private
              key.
            </p>
          )}
          {same && (
            <p className="sm">
              Both objects will use the same key. Two different keys, kept in two places, is safer.
            </p>
          )}
          {save.error && <Banner tone="bad">{errorMessage(save.error)}</Banner>}
        </div>
      </Modal>
    </>
  );
}
