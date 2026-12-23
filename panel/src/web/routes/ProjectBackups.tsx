import {
  IconAlertTriangle,
  IconCheck,
  IconCopy,
  IconDatabaseExport,
  IconDownload,
  IconKey,
  IconPlugConnected,
  IconTrash,
} from "@tabler/icons-react";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { useEffect, useReducer, useRef, useState } from "react";
import { BackupList } from "../components/BackupList";
import { BackupsR2Help } from "../components/BackupsR2Help";
import { Modal } from "../components/Dialog";
import { Gated } from "../components/Gated";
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
  Tag,
  TextInput,
  Time,
} from "../components/ui";
import { useProjectAccess } from "../lib/access";
import {
  type AgeKeyPair,
  downloadText,
  generateAgeKey,
  isAgeRecipient,
  KEY_CONFIRM_CHARS,
  keyFileText,
  lastChars,
} from "../lib/agekey";
import {
  type BackupTarget,
  backupApi,
  backupTargetQuery,
  projectBackupsQuery,
  sealCredentials,
  testErrorText,
} from "../lib/backups";
import { errorMessage } from "../lib/errors";
import { useTitle } from "../lib/title";
import { NoAccess } from "./Members";

// The words that sit next to the key, and again in the confirm step. Plain, and the
// same in both places on purpose.
export const LOST_KEY_WARNING =
  "If you lose this private key, every backup made with it is lost for good. modulo cannot decrypt your backups and cannot recover the key. Keep the key somewhere safe and apart from this account.";

type KeyMode = "keep" | "generate" | "paste" | null;
type Detail = Extract<BackupTarget, { endpoint: string }>;
const isDetail = (t: BackupTarget | undefined): t is Detail => !!t && "endpoint" in t;

export function ProjectBackups({ slug }: { slug: string }) {
  useTitle("Backups");
  const access = useProjectAccess(slug);
  const target = useQuery(backupTargetQuery(slug));

  if (access.loading || target.isPending) return <PageHeader title="Backups" sub={slug} />;
  if (!access.can("backup.view")) return <NoAccess needs={access.needs("backup.view")} />;
  if (target.isError) {
    return (
      <>
        <PageHeader title="Backups" sub={access.project?.name ?? slug} />
        <ErrorBanner error={target.error} retry={() => void target.refetch()} />
      </>
    );
  }
  const canManage = access.can("backup.manage");
  return (
    <div className="pg">
      <PageHeader
        label={`${slug} · your own bucket`}
        title="Backups"
        sub="Encrypted to a key only you hold, before upload. modulo never sees your backups."
      />
      <Rise i={1}>
        <Status
          target={target.data}
          canManage={canManage}
          slug={slug}
          needs={access.needs("backup.manage")}
        />
      </Rise>
      {target.data.configured && (
        <Rise i={2}>
          <DeletedDatabases slug={slug} />
        </Rise>
      )}
      {canManage && (
        <Rise i={3}>
          <Settings slug={slug} target={isDetail(target.data) ? target.data : undefined} />
        </Rise>
      )}
    </div>
  );
}

// ---- backups whose database is gone ----------------------------------------------

function DeletedDatabases({ slug }: { slug: string }) {
  const q = useQuery(projectBackupsQuery(slug));
  const gone = q.data?.backups.filter((b) => !b.databaseExists) ?? [];
  if (gone.length === 0) return null;
  return (
    <div className="card" style={{ marginBottom: 12 }}>
      <div className="card-h">
        <h3>Backups of deleted databases</h3>
      </div>
      <div className="card-b stack" style={{ gap: 12 }}>
        <p className="muted sm">
          These databases no longer exist. Their backups are still in your bucket, and can be
          restored into a new database.
        </p>
        <BackupList slug={slug} backups={gone} showDatabase empty="" />
      </div>
    </div>
  );
}

// ---- what is going on -------------------------------------------------------

function Status({
  target,
  canManage,
  slug,
  needs,
}: {
  target: BackupTarget;
  canManage: boolean;
  slug: string;
  needs?: string;
}) {
  const qc = useQueryClient();
  const toast = useToast();
  const test = useMutation({
    mutationFn: () => backupApi.test(slug),
    onSuccess: async () => {
      toast("Testing the connection");
      await qc.invalidateQueries({ queryKey: ["project", slug, "backup-target"] });
    },
  });

  if (!target.configured) {
    return (
      <Empty icon={<IconDatabaseExport {...ico} className="ico lg" />} title="Backups are off">
        Backups are off for this project until you connect your own bucket.
        {canManage
          ? " Fill in the form below: modulo never sees your backups, because they are encrypted to a key only you hold."
          : " An admin of this project can set them up."}
      </Empty>
    );
  }
  const t = target.test;
  return (
    <div className="card" style={{ marginBottom: 12 }}>
      <div className="card-h">
        <h3>Backup target</h3>
        {target.enabled ? <Tag tone="accent">On</Tag> : <Tag>Paused</Tag>}
      </div>
      <div className="card-b stack" style={{ gap: 12 }}>
        <div className="pg-stats three" style={{ marginBottom: 0 }}>
          <div className="pg-stat">
            <div className="label">key fingerprint</div>
            <div className="pg-big pg-fp">
              <span className="mono">{target.recipientFingerprint}</span>
            </div>
            <div className="pg-sm">
              {target.includeRedis ? "Redis databases included" : "Postgres databases only"}
            </div>
          </div>
          <div className="pg-stat">
            <div className="label">bucket</div>
            <div className="pg-big pg-fp">
              <span className="mono" title="bucket and folder">
                {isDetail(target) ? `${target.bucket}/${target.prefix}` : "hidden"}
              </span>
            </div>
            <div className="pg-sm">encrypted before upload</div>
          </div>
          <div className="pg-stat">
            <div className="label">state</div>
            <div className="pg-big">{target.enabled ? "On" : "Paused"}</div>
            <div className="pg-sm">
              {target.testing
                ? "testing the connection"
                : t.ok === true
                  ? "last test passed"
                  : t.ok === false
                    ? "last test failed"
                    : "not tested yet"}
            </div>
          </div>
        </div>
        {target.testing ? (
          <Banner tone="run">Testing the connection…</Banner>
        ) : t.ok === true ? (
          <Banner tone="ok" icon={<IconCheck {...ico} />}>
            <b>The connection works.</b> Tested{" "}
            {t.testedAt ? <Time iso={t.testedAt} /> : "just now"}.
          </Banner>
        ) : t.ok === false ? (
          <Banner tone="bad" icon={<IconAlertTriangle {...ico} />}>
            <b>The last test failed.</b> {testErrorText(t.errorCode)} Backups don't run until a test
            passes.
          </Banner>
        ) : (
          <Banner tone="info">
            Not tested yet. Backups don't run until the connection test passes.
          </Banner>
        )}
        {test.error && (
          <p className="sm" role="alert" style={{ color: "var(--bad)" }}>
            {errorMessage(test.error)}
          </p>
        )}
        {canManage && (
          <div>
            <Gated allowed={canManage} needs={needs}>
              <Btn
                icon={<IconPlugConnected {...ico} />}
                loading={test.isPending || target.testing}
                onClick={() => test.mutate()}
              >
                Test connection
              </Btn>
            </Gated>
          </div>
        )}
      </div>
    </div>
  );
}

// ---- the form ---------------------------------------------------------------

function Settings({ slug, target }: { slug: string; target?: Detail }) {
  const qc = useQueryClient();
  const toast = useToast();
  const existing = !!target;

  const [endpoint, setEndpoint] = useState("");
  const [bucket, setBucket] = useState("");
  const [prefix, setPrefix] = useState("");
  const [accessKey, setAccessKey] = useState("");
  const [secretKey, setSecretKey] = useState("");
  const [includeRedis, setIncludeRedis] = useState(false);
  const [enabled, setEnabled] = useState(true);
  const [mode, setMode] = useState<KeyMode>(existing ? "keep" : null);
  const [pasted, setPasted] = useState("");
  const [pastedOk, setPastedOk] = useState<boolean | null>(null);
  const [saved, setSaved] = useState(false); // "I have saved the private key"
  const [confirmOpen, setConfirmOpen] = useState(false);
  const [retype, setRetype] = useState("");
  const [removeOpen, setRemoveOpen] = useState(false);
  const [typed, setTyped] = useState("");
  const [keyError, setKeyError] = useState<string | null>(null);
  const [, redraw] = useReducer((n: number) => n + 1, 0);

  // The private key lives in this ref and nowhere else: not in state, the query
  // cache, storage, a URL or the server. It is dropped when the page goes away.
  const keyRef = useRef<AgeKeyPair | null>(null);
  useEffect(
    () => () => {
      keyRef.current = null;
    },
    [],
  );

  // Fill the form from the saved settings, once per saved version.
  const version = target?.updatedAt;
  // biome-ignore lint/correctness/useExhaustiveDependencies: refill only when the saved version changes
  useEffect(() => {
    if (!target) return;
    setEndpoint(target.endpoint);
    setBucket(target.bucket);
    setPrefix(target.prefix);
    setIncludeRedis(target.includeRedis);
    setEnabled(target.enabled);
  }, [version]);

  const endpointChanged = !existing || endpoint.trim() !== target?.endpoint;
  const needCreds = endpointChanged;
  const haveCreds = accessKey.trim() !== "" && secretKey !== "";
  const credsOk = needCreds
    ? haveCreds
    : accessKey.trim() === "" && secretKey === ""
      ? true
      : haveCreds;

  const key = keyRef.current;
  const recipient =
    mode === "keep"
      ? target?.ageRecipient
      : mode === "generate"
        ? key?.recipient
        : mode === "paste" && pastedOk
          ? pasted.trim()
          : undefined;
  const keyOk =
    mode === "keep" ||
    (mode === "generate" && !!key && saved) ||
    (mode === "paste" && pastedOk === true);
  const newKey = mode === "generate" || mode === "paste";
  const canSave = endpoint.trim() !== "" && bucket.trim() !== "" && credsOk && keyOk && !!recipient;

  async function makeKey() {
    setKeyError(null);
    try {
      keyRef.current = await generateAgeKey();
      setSaved(false);
      setRetype("");
      setMode("generate");
      redraw();
    } catch {
      setKeyError(
        "This browser couldn't make a key. Use a current browser, or paste a key you made with age-keygen.",
      );
    }
  }

  async function checkPasted(v: string) {
    setPasted(v);
    const s = v.trim();
    setPastedOk(s === "" ? null : await isAgeRecipient(s));
  }

  const save = useMutation({
    mutationFn: async () => {
      const creds = haveCreds ? await sealCredentials(accessKey.trim(), secretKey) : undefined;
      return backupApi.put(slug, {
        endpoint: endpoint.trim(),
        bucket: bucket.trim(),
        prefix: prefix.trim() || undefined,
        includeRedis,
        enabled,
        ageRecipient: recipient ?? "",
        credentials: creds,
      });
    },
    onSuccess: async () => {
      // Whatever was typed is gone as soon as it is saved, the key included.
      setAccessKey("");
      setSecretKey("");
      keyRef.current = null;
      setMode("keep");
      setPasted("");
      setPastedOk(null);
      setSaved(false);
      setRetype("");
      setConfirmOpen(false);
      toast(newKey ? "Backup settings saved with a new key" : "Backup settings saved");
      await qc.invalidateQueries({ queryKey: ["project", slug, "backup-target"] });
    },
  });

  const remove = useMutation({
    mutationFn: () => backupApi.remove(slug, typed),
    onSuccess: async () => {
      setRemoveOpen(false);
      setTyped("");
      toast("Backups turned off for this project");
      await qc.invalidateQueries({ queryKey: ["project", slug, "backup-target"] });
    },
  });

  function submit() {
    if (!canSave) return;
    if (newKey) {
      setRetype("");
      save.reset();
      setConfirmOpen(true);
    } else {
      save.mutate();
    }
  }

  const retypeOk = mode !== "generate" || (!!key && retype.trim() === lastChars(key.privateKey));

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
          <h3>{existing ? "Settings" : "Connect your own bucket"}</h3>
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
            hint="Backups go under this folder in the bucket. Default: modulo/"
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
            hint={needCreds ? undefined : "Leave both blank to keep the saved ones."}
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
              checked={includeRedis}
              onChange={(e) => setIncludeRedis(e.target.checked)}
            />
            <span>Include Redis databases</span>
          </label>
          <label className="row" style={{ gap: 8 }}>
            <input
              type="checkbox"
              checked={enabled}
              onChange={(e) => setEnabled(e.target.checked)}
            />
            <span>Back up on a schedule (once the connection test passes)</span>
          </label>

          <fieldset className="stack" style={{ gap: 10, border: 0, padding: 0, margin: 0 }}>
            <legend className="sm" style={{ marginBottom: 6, fontWeight: 500 }}>
              Encryption key
            </legend>
            <p className="muted sm">
              Backups are encrypted to a public key before they leave modulo. Only the private key
              can open them, and modulo never has it.
            </p>
            {existing && mode === "keep" && target && (
              <p className="sm">
                Backups use the key with fingerprint{" "}
                <b className="mono">{target.recipientFingerprint}</b>. Older backups need the
                private key that matches it.
              </p>
            )}
            {mode === "generate" && key && (
              <GeneratedKey slug={slug} pair={key} saved={saved} onSaved={setSaved} />
            )}
            {mode === "paste" && (
              <Field
                label="Your public key"
                hint={
                  pastedOk === false
                    ? "That isn't a valid age public key."
                    : "It starts with age1. Make one with age-keygen, and keep the private key to yourself."
                }
                error={pastedOk === false}
              >
                <TextInput
                  mono
                  placeholder="age1…"
                  value={pasted}
                  maxLength={100}
                  error={pastedOk === false}
                  onChange={(e) => void checkPasted(e.target.value)}
                />
              </Field>
            )}
            {keyError && (
              <p className="sm" role="alert" style={{ color: "var(--bad)" }}>
                {keyError}
              </p>
            )}
            {mode !== "generate" && (
              <div className="row" style={{ gap: 8, flexWrap: "wrap" }}>
                <Btn icon={<IconKey {...ico} />} onClick={() => void makeKey()} type="button">
                  {existing ? "Replace with a new key pair" : "Generate a key pair here"}
                </Btn>
                {mode !== "paste" && (
                  <Btn kind="ghost" type="button" onClick={() => setMode("paste")}>
                    I already have a key
                  </Btn>
                )}
                {mode === "paste" && existing && (
                  <Btn kind="ghost" type="button" onClick={() => setMode("keep")}>
                    Keep the current key
                  </Btn>
                )}
              </div>
            )}
            {newKey && existing && (
              <Banner tone="info">
                A new key protects <b>future</b> backups only. Backups made with the old key still
                need the old private key.
              </Banner>
            )}
            <Banner tone="bad" icon={<IconAlertTriangle {...ico} />}>
              {LOST_KEY_WARNING}
            </Banner>
          </fieldset>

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
            {existing && (
              <Btn
                kind="danger"
                type="button"
                icon={<IconTrash {...ico} />}
                onClick={() => {
                  setTyped("");
                  remove.reset();
                  setRemoveOpen(true);
                }}
              >
                Turn off backups
              </Btn>
            )}
          </div>
          {!canSave && mode === "generate" && key && !saved && (
            <p className="muted sm">
              Save is available once you tick "I have saved the private key".
            </p>
          )}
        </div>
      </form>

      <Modal
        open={confirmOpen}
        onOpenChange={setConfirmOpen}
        title="Save with this key?"
        description={LOST_KEY_WARNING}
        footer={
          <>
            <Btn onClick={() => setConfirmOpen(false)}>Cancel</Btn>
            <Btn
              kind="primary"
              loading={save.isPending}
              disabled={!retypeOk}
              onClick={() => save.mutate()}
            >
              Save settings
            </Btn>
          </>
        }
      >
        {mode === "generate" ? (
          <Field label={`Type the last ${KEY_CONFIRM_CHARS} characters of the private key`}>
            <TextInput
              mono
              value={retype}
              autoComplete="off"
              spellCheck={false}
              maxLength={KEY_CONFIRM_CHARS + 4}
              onChange={(e) => setRetype(e.target.value)}
            />
          </Field>
        ) : (
          <p className="sm">
            You are using a public key you made yourself. Check that you still have its private key.
          </p>
        )}
        {save.error && (
          <div style={{ marginTop: 12 }}>
            <Banner tone="bad">{errorMessage(save.error)}</Banner>
          </div>
        )}
      </Modal>

      <Modal
        open={removeOpen}
        onOpenChange={setRemoveOpen}
        title="Turn off backups?"
        description="modulo stops backing up this project and forgets the bucket and its credentials. The backups already in your bucket stay there: modulo never deletes them."
        footer={
          <>
            <Btn onClick={() => setRemoveOpen(false)}>Cancel</Btn>
            <Btn
              kind="danger"
              icon={<IconTrash {...ico} />}
              loading={remove.isPending}
              disabled={typed !== slug}
              onClick={() => remove.mutate()}
            >
              Turn off backups
            </Btn>
          </>
        }
      >
        <Field label={`Type ${slug} to confirm`}>
          <TextInput
            mono
            value={typed}
            autoComplete="off"
            onChange={(e) => setTyped(e.target.value)}
          />
        </Field>
        {remove.error && (
          <div style={{ marginTop: 12 }}>
            <Banner tone="bad">{errorMessage(remove.error)}</Banner>
          </div>
        )}
      </Modal>
    </>
  );
}

// ---- the private key, shown once -------------------------------------------

export function GeneratedKey({
  slug,
  pair,
  saved,
  onSaved,
}: {
  slug: string;
  pair: AgeKeyPair;
  saved: boolean;
  onSaved: (v: boolean) => void;
}) {
  const toast = useToast();
  return (
    <div className="stack" style={{ gap: 10 }}>
      <Banner tone="info" icon={<IconKey {...ico} />}>
        <b>This is your private key. It is shown once.</b> It was made in this browser and modulo
        never receives it. Copy it or download it now.
      </Banner>
      <div>
        <div className="muted sm">Private key</div>
        <code
          className="mono"
          data-testid="age-private-key"
          style={{
            display: "block",
            wordBreak: "break-all",
            padding: "8px 10px",
            border: "1px solid var(--line)",
            borderRadius: 6,
          }}
        >
          {pair.privateKey}
        </code>
      </div>
      <div>
        <div className="muted sm">Public key (safe to share)</div>
        <code
          className="mono"
          data-testid="age-public-key"
          style={{ display: "block", wordBreak: "break-all" }}
        >
          {pair.recipient}
        </code>
      </div>
      <div className="row" style={{ gap: 8, flexWrap: "wrap" }}>
        <Btn
          type="button"
          icon={<IconCopy {...ico} />}
          onClick={() => {
            navigator.clipboard
              .writeText(pair.privateKey)
              .then(() => toast("Private key copied"))
              .catch(() => toast("Couldn't copy: select the key and copy it by hand"));
          }}
        >
          Copy
        </Btn>
        <Btn
          type="button"
          icon={<IconDownload {...ico} />}
          onClick={() => downloadText(`modulo-backup-key-${slug}.txt`, keyFileText(pair))}
        >
          Download
        </Btn>
      </div>
      <label className="row" style={{ gap: 8 }}>
        <input type="checkbox" checked={saved} onChange={(e) => onSaved(e.target.checked)} />
        <span>I have saved the private key</span>
      </label>
    </div>
  );
}
