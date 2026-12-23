import { MaxDatabasesPerProject } from "@shared/contracts";
import {
  IconAlertTriangle,
  IconInfoCircle,
  IconKey,
  IconRefresh,
  IconTrash,
} from "@tabler/icons-react";
import { useState } from "react";
import { deleteBlockedText, SKIP_WORD } from "../lib/backups";
import { ApiFailure, errorMessage } from "../lib/errors";
import type { DatabaseRow } from "../lib/queries";
import { urlVar } from "./DatabaseCard";
import { Modal } from "./Dialog";
import { Select } from "./Select";
import { Banner, Btn, Field, ico, TextInput } from "./ui";

// The API turns the database's limit and collision triggers into plain messages
// in `message`; show those as they are, and fall back to the code's own text.
export function dbErrorMessage(err: unknown): string {
  if (err instanceof ApiFailure && typeof err.body.message === "string" && err.body.message) {
    return err.body.message;
  }
  return errorMessage(err);
}

// `managed`: the app's modulo.yml owns its database links, so they can't be changed here.
export type AppRef = { slug: string; name: string; managed?: boolean };
export type LinkChoice = { app: string; envKey?: string };

// Same shape as the databases.slug CHECK. The API validates again.
export function nameProblem(name: string): string | null {
  if (!name) return "Enter a name.";
  if (name.length > 30 || !/^[a-z]([a-z0-9-]{0,28}[a-z0-9])?$/.test(name) || name.includes("--")) {
    return "Start with a letter. Use lowercase letters, numbers and single dashes, up to 30 characters.";
  }
  if (name.startsWith("modulo-")) return "That name is reserved.";
  return null;
}

export function envKeyProblem(key: string): string | null {
  if (!/^[A-Za-z_][A-Za-z0-9_]{0,127}$/.test(key)) {
    return "Use letters, digits and underscores, not starting with a digit.";
  }
  if (key === "PORT" || key === "HOSTNAME" || key.startsWith("MODULO_")) {
    return "That name is reserved.";
  }
  return null;
}

// The variable a link gets by default, and the name suggested when it is taken.
export function takenKeys(all: DatabaseRow[], app: string, except?: string): Set<string> {
  const out = new Set<string>();
  for (const d of all) {
    if (d.name === except) continue;
    for (const l of d.links) if (l.app === app) out.add(l.envKey);
  }
  return out;
}

export function freeKey(kind: string, taken: Set<string>): string {
  const base = urlVar(kind);
  if (!taken.has(base)) return base;
  for (let i = 2; i < 50; i++) if (!taken.has(`${base}_${i}`)) return `${base}_${i}`;
  return `${base}_X`;
}

const VERSION_LABELS = (v: { postgres: string[]; redis: string[] }) => [
  ...v.postgres.map((n) => ({ value: `postgres:${n}`, label: `Postgres ${n}` })),
  ...v.redis.map((n) => ({ value: `redis:${n}`, label: `Redis ${n}` })),
];
export const DEFAULT_VERSIONS = { postgres: ["18", "17"], redis: ["8", "7"] };

export function AddDatabaseDialog({
  open,
  onOpenChange,
  apps,
  existing,
  versions,
  pending,
  error,
  onSubmit,
}: {
  open: boolean;
  onOpenChange: (o: boolean) => void;
  apps: AppRef[];
  existing: DatabaseRow[];
  versions?: { postgres: string[]; redis: string[] };
  pending: boolean;
  error: unknown;
  onSubmit: (v: { name: string; kind: string; version: string; links: LinkChoice[] }) => void;
}) {
  const options = VERSION_LABELS(versions ?? DEFAULT_VERSIONS);
  const [type, setType] = useState(options[0]?.value ?? "postgres:18");
  const [name, setName] = useState("");
  const [picked, setPicked] = useState<Record<string, string>>({}); // app -> typed variable name
  const [kind, version] = type.split(":") as [string, string];
  const nameErr = name ? nameProblem(name) : null;
  const atLimit = existing.length >= MaxDatabasesPerProject;

  // One row per chosen app. A variable name is asked for only when the default
  // is already used by another database linked to that app.
  const rows = apps
    .filter((a) => a.slug in picked)
    .map((a) => {
      const taken = takenKeys(existing, a.slug);
      const dflt = urlVar(kind);
      return { app: a, needsName: taken.has(dflt), suggestion: freeKey(kind, taken), taken };
    });
  const keyOf = (r: (typeof rows)[number]) =>
    r.needsName ? picked[r.app.slug] || r.suggestion : undefined;
  const keyProblems = rows.map((r) => {
    const k = keyOf(r);
    if (!k) return null;
    return envKeyProblem(k) ?? (r.taken.has(k) ? "Another database already uses that name." : null);
  });
  const valid = !nameProblem(name) && keyProblems.every((p) => !p) && !atLimit;

  return (
    <Modal
      open={open}
      onOpenChange={onOpenChange}
      title="Add database"
      footer={
        <>
          <Btn onClick={() => onOpenChange(false)}>Cancel</Btn>
          <Btn
            kind="primary"
            loading={pending}
            disabled={!valid}
            onClick={() =>
              onSubmit({
                name,
                kind,
                version,
                links: rows.map((r) => ({ app: r.app.slug, envKey: keyOf(r) })),
              })
            }
          >
            Create database
          </Btn>
        </>
      }
    >
      <form
        className="stack"
        style={{ gap: 14 }}
        onSubmit={(e) => {
          e.preventDefault();
          if (valid && !pending) {
            onSubmit({
              name,
              kind,
              version,
              links: rows.map((r) => ({ app: r.app.slug, envKey: keyOf(r) })),
            });
          }
        }}
      >
        <Field label="Type">
          <Select
            label="Type"
            value={type}
            onValueChange={(v) => {
              setType(v);
            }}
            options={options}
          />
        </Field>
        <Field
          label="Name"
          hint={
            nameErr ??
            "Lowercase letters, numbers and dashes. This becomes the host name inside the project."
          }
          error={!!nameErr}
        >
          <TextInput
            mono
            autoFocus
            value={name}
            placeholder="analytics"
            autoComplete="off"
            spellCheck={false}
            error={!!nameErr}
            onChange={(e) => setName(e.target.value)}
          />
        </Field>
        <fieldset className="stack" style={{ gap: 8, border: 0, padding: 0, margin: 0 }}>
          <legend className="sm" style={{ marginBottom: 6, fontWeight: 500 }}>
            Link to apps
          </legend>
          {apps.length === 0 ? (
            <span className="muted sm">This project has no apps yet. You can link one later.</span>
          ) : (
            apps.map((a) => (
              <label key={a.slug} className="row" style={{ gap: 8 }}>
                <input
                  type="checkbox"
                  checked={a.slug in picked}
                  onChange={(e) =>
                    setPicked((p) => {
                      const n = { ...p };
                      if (e.target.checked) n[a.slug] = "";
                      else delete n[a.slug];
                      return n;
                    })
                  }
                />
                <b>{a.name}</b>
                <span className="mono muted sm">{a.slug}</span>
              </label>
            ))
          )}
          <span className="hint muted sm">
            Adds a variable to these apps. They need a redeploy to pick it up.
          </span>
        </fieldset>
        {rows.map((r, i) =>
          r.needsName ? (
            <Field
              key={r.app.slug}
              label={`Variable name in ${r.app.slug}`}
              error={!!keyProblems[i]}
              hint={
                keyProblems[i] ?? (
                  <>
                    <span className="mono">{urlVar(kind)}</span> is already used by another database
                    in {r.app.slug}, so this one needs another name.
                  </>
                )
              }
            >
              <TextInput
                mono
                value={picked[r.app.slug] || r.suggestion}
                autoComplete="off"
                spellCheck={false}
                error={!!keyProblems[i]}
                onChange={(e) => setPicked((p) => ({ ...p, [r.app.slug]: e.target.value }))}
              />
            </Field>
          ) : null,
        )}
        {atLimit && (
          <Banner tone="bad">
            <b>Can't create another database.</b> This project already uses {existing.length} of{" "}
            {MaxDatabasesPerProject} databases. Delete one, or ask a platform admin to raise the
            limit.
          </Banner>
        )}
        {!!error && <Banner tone="bad">{dbErrorMessage(error)}</Banner>}
        {/* Enter submits the form from the text field. */}
        <button type="submit" hidden />
      </form>
    </Modal>
  );
}

// Mount with key={db.id} so the choices reset for each database.
export function LinkAppsDialog({
  db,
  onClose,
  apps,
  all,
  pending,
  error,
  onSave,
}: {
  db: DatabaseRow | null;
  onClose: () => void;
  apps: AppRef[];
  all: DatabaseRow[];
  pending: boolean;
  error: unknown;
  onSave: (changes: { put: LinkChoice[]; remove: string[] }) => void;
}) {
  const current = new Map((db?.links ?? []).map((l) => [l.app, l.envKey]));
  const [on, setOn] = useState<Set<string>>(new Set(current.keys()));
  const [typed, setTyped] = useState<Record<string, string>>({});

  const rows = apps.map((a) => {
    const taken = takenKeys(all, a.slug, db?.name);
    const existing = current.get(a.slug);
    const needsName = !existing && !!db && taken.has(urlVar(db.kind));
    const key =
      existing ?? (needsName && db ? typed[a.slug] || freeKey(db.kind, taken) : undefined);
    const problem =
      !existing && key && on.has(a.slug)
        ? (envKeyProblem(key) ??
          (taken.has(key) ? "Another database already uses that name." : null))
        : null;
    return { a, existing, needsName, key, problem };
  });
  const bad = rows.some((r) => r.problem);
  const put = rows
    .filter((r) => on.has(r.a.slug) && !r.existing)
    .map((r) => ({ app: r.a.slug, envKey: r.needsName ? r.key : undefined }));
  const remove = [...current.keys()].filter((a) => !on.has(a));
  const changed = put.length > 0 || remove.length > 0;

  return (
    <Modal
      open={!!db}
      onOpenChange={(o) => !o && onClose()}
      title={`Link apps to ${db?.name ?? ""}`}
      description={
        db ? (
          <>
            Linked apps get <span className="mono">{urlVar(db.kind)}</span> at their next deploy.
            Running containers keep what they have until you redeploy.
          </>
        ) : undefined
      }
      footer={
        <>
          <Btn onClick={onClose}>Cancel</Btn>
          <Btn
            kind="primary"
            loading={pending}
            disabled={!changed || bad}
            onClick={() => onSave({ put, remove })}
          >
            Save links
          </Btn>
        </>
      }
    >
      {db && (
        <div className="stack" style={{ gap: 10 }}>
          {apps.length === 0 && <span className="muted sm">This project has no apps yet.</span>}
          {rows.map((r) => (
            <div key={r.a.slug} className="row" style={{ flexWrap: "wrap" }}>
              <label className="row" style={{ gap: 8 }}>
                <input
                  type="checkbox"
                  checked={on.has(r.a.slug)}
                  disabled={r.a.managed}
                  onChange={(e) =>
                    setOn((s) => {
                      const n = new Set(s);
                      if (e.target.checked) n.add(r.a.slug);
                      else n.delete(r.a.slug);
                      return n;
                    })
                  }
                />
                <b>{r.a.name}</b>
              </label>
              {r.existing && <span className="tag">linked</span>}
              {r.a.managed && <span className="tag">Managed by modulo.yml</span>}
              <span className="sp" />
              {r.needsName && on.has(r.a.slug) ? (
                <TextInput
                  mono
                  aria-label={`Variable name in ${r.a.slug}`}
                  style={{ width: 200 }}
                  value={typed[r.a.slug] ?? r.key ?? ""}
                  error={!!r.problem}
                  onChange={(e) => setTyped((t) => ({ ...t, [r.a.slug]: e.target.value }))}
                />
              ) : (
                <span className="mono muted sm">{r.key ?? urlVar(db.kind)}</span>
              )}
              {r.problem && (
                <span className="hint err sm" style={{ flexBasis: "100%" }}>
                  {r.problem}
                </span>
              )}
            </div>
          ))}
          <Banner tone="info" icon={<IconInfoCircle {...ico} />}>
            <span className="sm">
              Unlinking removes the variable at the next deploy. It does not delete any data.
            </span>
          </Banner>
          {!!error && <Banner tone="bad">{dbErrorMessage(error)}</Banner>}
        </div>
      )}
    </Modal>
  );
}

export function RestartDialog({
  db,
  onClose,
  pending,
  error,
  onConfirm,
}: {
  db: DatabaseRow | null;
  onClose: () => void;
  pending: boolean;
  error: unknown;
  onConfirm: () => void;
}) {
  return (
    <Modal
      open={!!db}
      onOpenChange={(o) => !o && onClose()}
      title={`Restart ${db?.name ?? ""}?`}
      description="Connected apps lose their connection for a few seconds while the database restarts. Data is kept."
      footer={
        <>
          <Btn onClick={onClose}>Cancel</Btn>
          <Btn kind="primary" icon={<IconRefresh {...ico} />} loading={pending} onClick={onConfirm}>
            Restart
          </Btn>
        </>
      }
    >
      <Banner tone="info" icon={<IconInfoCircle {...ico} />}>
        <span className="sm">Open connections to it end.</span>
      </Banner>
      {!!error && <Banner tone="bad">{dbErrorMessage(error)}</Banner>}
    </Modal>
  );
}

export function RotateDialog({
  db,
  onClose,
  pending,
  error,
  onConfirm,
}: {
  db: DatabaseRow | null;
  onClose: () => void;
  pending: boolean;
  error: unknown;
  onConfirm: () => void;
}) {
  return (
    <Modal
      open={!!db}
      onOpenChange={(o) => !o && onClose()}
      title={`Rotate the password of ${db?.name ?? ""}?`}
      description="modulo generates a new password and redeploys the linked apps so they pick it up. No password is shown or typed."
      footer={
        <>
          <Btn onClick={onClose}>Cancel</Btn>
          <Btn
            kind="primary"
            icon={<IconKey {...ico} />}
            loading={pending}
            disabled={db?.status !== "ready"}
            onClick={onConfirm}
          >
            Rotate password
          </Btn>
        </>
      }
    >
      {db && (
        <div className="stack" style={{ gap: 14 }}>
          <div className="sm">
            <div className="label" style={{ marginBottom: 8 }}>
              Apps that will be redeployed
            </div>
            {db.links.length === 0 ? (
              <span className="muted">No app is linked to it.</span>
            ) : (
              <div className="stack" style={{ gap: 6 }}>
                {db.links.map((l) => (
                  <div key={l.app} className="row">
                    <b>{l.app}</b>
                    <span className="mono muted">{l.envKey}</span>
                  </div>
                ))}
              </div>
            )}
          </div>
          <Banner tone="run" icon={<IconAlertTriangle {...ico} />}>
            <span className="sm">
              Those apps may fail to open new database connections until their redeploy finishes.
            </span>
          </Banner>
          {!!error && <Banner tone="bad">{dbErrorMessage(error)}</Banner>}
        </div>
      )}
    </Modal>
  );
}

// Mount with key={db.id} so the typed text resets for each database.
export function DeleteDatabaseDialog({
  db,
  onClose,
  pending,
  error,
  canSkip,
  onConfirm,
}: {
  db: DatabaseRow | null;
  onClose: () => void;
  pending: boolean;
  error: unknown;
  // backup.manage: whether this person may delete without the final backup.
  canSkip: boolean;
  onConfirm: (confirm: string, skip?: string) => void;
}) {
  const [typed, setTyped] = useState("");
  // The "no backup" path: asked for, or offered because the last try was stopped.
  const [skipping, setSkipping] = useState(false);
  const [skipTyped, setSkipTyped] = useState("");
  const withFinal = !!db?.finalBackup;
  const skip = withFinal && skipping;
  return (
    <Modal
      open={!!db}
      onOpenChange={(o) => !o && onClose()}
      title={`Delete ${db?.name ?? ""}?`}
      description="This removes the database and its data volume. It can't be undone."
      footer={
        <>
          <Btn onClick={onClose}>Cancel</Btn>
          <Btn
            kind="danger"
            icon={<IconTrash {...ico} />}
            loading={pending}
            disabled={!db || typed !== db.name || (skip && skipTyped !== SKIP_WORD)}
            onClick={() => db && onConfirm(typed, skip ? skipTyped : undefined)}
          >
            Delete database
          </Btn>
        </>
      }
    >
      {db && (
        <div className="stack" style={{ gap: 14 }}>
          {!!db.deleteBlockedCode && (
            <Banner tone="bad">{deleteBlockedText(db.deleteBlockedCode)}</Banner>
          )}
          {withFinal && !skip && (
            <Banner tone="info" icon={<IconInfoCircle {...ico} />}>
              <b>A final backup is made first.</b> modulo dumps this database to your backup bucket
              before it removes anything. If the backup fails, nothing is deleted.
            </Banner>
          )}
          {skip && (
            <Banner tone="bad" icon={<IconAlertTriangle {...ico} />}>
              <b>No backup will exist.</b> Deleting this database destroys its data for good.
            </Banner>
          )}
          {!withFinal && (
            <Banner tone="bad" icon={<IconAlertTriangle {...ico} />}>
              <b>There will be no backup.</b>{" "}
              {db.kind === "redis"
                ? "This project does not back up Redis databases (turn on Redis in its backup settings first)."
                : "This project has no working backup bucket."}{" "}
              Deleting this database destroys its data for good.
            </Banner>
          )}
          <div className="sm">
            <div className="label" style={{ marginBottom: 8 }}>
              Apps that lose their variable at the next deploy
            </div>
            {db.links.length === 0 ? (
              <span className="muted">No app is linked to it.</span>
            ) : (
              <>
                <div className="stack" style={{ gap: 6 }}>
                  {db.links.map((l) => (
                    <div key={l.app} className="row">
                      <b>{l.app}</b>
                      <span className="mono muted">{l.envKey}</span>
                    </div>
                  ))}
                </div>
                <p className="muted" style={{ marginTop: 8 }}>
                  Running containers keep a dead URL until you redeploy them.
                </p>
              </>
            )}
          </div>
          <Field label={`Type ${db.name} to confirm`}>
            <TextInput
              mono
              autoFocus
              value={typed}
              autoComplete="off"
              spellCheck={false}
              onChange={(e) => setTyped(e.target.value)}
            />
          </Field>
          {withFinal && canSkip && !skipping && (
            <button type="button" className="link sm" onClick={() => setSkipping(true)}>
              Delete without a final backup
            </button>
          )}
          {skip && (
            <Field label={`Type ${SKIP_WORD} to delete without a backup`}>
              <TextInput
                mono
                value={skipTyped}
                autoComplete="off"
                spellCheck={false}
                onChange={(e) => setSkipTyped(e.target.value)}
              />
            </Field>
          )}
          {!!error && <Banner tone="bad">{dbErrorMessage(error)}</Banner>}
        </div>
      )}
    </Modal>
  );
}
