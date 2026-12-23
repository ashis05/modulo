import { CrateQuotaDefaultMB, CrateQuotaMaxMB, CrateQuotaMinMB } from "@shared/contracts";
import { IconAlertTriangle, IconRefresh, IconTrash } from "@tabler/icons-react";
import { useState } from "react";
import { crateErrorMessage, formatMb } from "../lib/crates";
import type { CrateRow } from "../lib/queries";
import { Modal } from "./Dialog";
import { Select } from "./Select";
import { Banner, Btn, Field, ico, TextInput } from "./ui";

// The API turns the crate limit and collision triggers into plain messages in `message`.
// crateErrorMessage shows those as they are and falls back to the code's own text.
export { crateErrorMessage };

export type AppRef = { slug: string; name: string; managed?: boolean };

// Same shape as the buckets.slug CHECK (and `crateSlug` in the API). The API validates again.
export function crateNameProblem(name: string): string | null {
  if (!name) return "Enter a name.";
  if (name.length > 30 || !/^[a-z]([a-z0-9-]{0,28}[a-z0-9])?$/.test(name) || name.includes("--")) {
    return "Start with a letter. Use lowercase letters, numbers and single dashes, up to 30 characters.";
  }
  if (name.startsWith("modulo-")) return "That name is reserved.";
  return null;
}

// Same shape as bucket_links.env_prefix (CrateEnvPrefixPattern).
export function prefixProblem(prefix: string): string | null {
  if (!/^[A-Z][A-Z0-9_]{0,24}_$/.test(prefix)) {
    return "Capital letters, digits and underscores, ending in an underscore, such as UPLOADS_S3_.";
  }
  if (prefix.startsWith("MODULO_")) return "That prefix is reserved.";
  return null;
}

// "5120" -> 5120 or null. A whole number of MB inside the allowed range.
export function quotaProblem(text: string, min = CrateQuotaMinMB, max = CrateQuotaMaxMB) {
  if (!/^\d+$/.test(text)) return "Enter a whole number of megabytes.";
  const n = Number(text);
  if (n < min || n > max) return `Between ${formatMb(min)} and ${formatMb(max)}.`;
  return null;
}

export function AddCrateDialog({
  open,
  onOpenChange,
  existing,
  limit,
  pending,
  error,
  onSubmit,
}: {
  open: boolean;
  onOpenChange: (o: boolean) => void;
  existing: CrateRow[];
  limit: number;
  pending: boolean;
  error: unknown;
  onSubmit: (v: { name: string; quotaMb: number }) => void;
}) {
  const [name, setName] = useState("");
  const [quota, setQuota] = useState(String(CrateQuotaDefaultMB));
  const nameErr = name ? crateNameProblem(name) : null;
  const taken = existing.some((c) => c.name === name);
  const quotaErr = quotaProblem(quota);
  const atLimit = existing.length >= limit;
  const valid = !crateNameProblem(name) && !taken && !quotaErr && !atLimit;
  const submit = () => valid && !pending && onSubmit({ name, quotaMb: Number(quota) });
  return (
    <Modal
      open={open}
      onOpenChange={onOpenChange}
      title="Add crate"
      description="A crate is a private storage bucket for this project. Link it to an app and the app gets its S3 settings at the next deploy."
      footer={
        <>
          <Btn onClick={() => onOpenChange(false)}>Cancel</Btn>
          <Btn kind="primary" loading={pending} disabled={!valid} onClick={submit}>
            Create crate
          </Btn>
        </>
      }
    >
      <form
        className="stack"
        style={{ gap: 14 }}
        onSubmit={(e) => {
          e.preventDefault();
          submit();
        }}
      >
        {atLimit && (
          <Banner tone="run" icon={<IconAlertTriangle {...ico} />}>
            This project already has {limit} crates, the most it can have.
          </Banner>
        )}
        <Field
          label="Name"
          hint={
            nameErr ??
            (taken
              ? "A crate with that name already exists."
              : "Lowercase letters, numbers and dashes.")
          }
          error={!!nameErr || taken}
        >
          <TextInput
            mono
            autoFocus
            value={name}
            placeholder="uploads"
            autoComplete="off"
            spellCheck={false}
            error={!!nameErr || taken}
            onChange={(e) => setName(e.target.value)}
          />
        </Field>
        <Field
          label="Quota (MB)"
          hint={
            quotaErr ??
            "The quota is approximate: Garage checks it when a write starts, so a burst of writes can run a little over."
          }
          error={!!quotaErr}
        >
          <TextInput
            mono
            inputMode="numeric"
            value={quota}
            autoComplete="off"
            error={!!quotaErr}
            onChange={(e) => setQuota(e.target.value.trim())}
          />
        </Field>
        <Banner tone="info">
          <b>No backup.</b> A crate lives on one disk with no copy. If the disk fails, its files are
          lost.
        </Banner>
        {!!error && <Banner tone="bad">{crateErrorMessage(error)}</Banner>}
      </form>
    </Modal>
  );
}

export function QuotaDialog({
  crate,
  onClose,
  pending,
  error,
  onSubmit,
}: {
  crate: CrateRow | null;
  onClose: () => void;
  pending: boolean;
  error: unknown;
  onSubmit: (quotaMb: number) => void;
}) {
  const [quota, setQuota] = useState(String(crate?.quotaMb ?? CrateQuotaDefaultMB));
  const usedMb = crate?.bytesUsed ? Math.ceil(crate.bytesUsed / (1024 * 1024)) : 0;
  const err = quotaProblem(quota, Math.max(CrateQuotaMinMB, usedMb));
  const same = crate ? Number(quota) === crate.quotaMb : true;
  return (
    <Modal
      open={!!crate}
      onOpenChange={(o) => !o && onClose()}
      title={`Change the quota of ${crate?.name ?? ""}`}
      description="The new limit is applied within a minute. It is approximate, and it can't go below what the crate already holds."
      footer={
        <>
          <Btn onClick={onClose}>Cancel</Btn>
          <Btn
            kind="primary"
            loading={pending}
            disabled={!!err || same}
            onClick={() => onSubmit(Number(quota))}
          >
            Save quota
          </Btn>
        </>
      }
    >
      <form
        className="stack"
        style={{ gap: 14 }}
        onSubmit={(e) => {
          e.preventDefault();
          if (!err && !same && !pending) onSubmit(Number(quota));
        }}
      >
        <Field label="Quota (MB)" hint={err ?? undefined} error={!!err}>
          <TextInput
            mono
            autoFocus
            inputMode="numeric"
            value={quota}
            error={!!err}
            onChange={(e) => setQuota(e.target.value.trim())}
          />
        </Field>
        {!!error && <Banner tone="bad">{crateErrorMessage(error)}</Banner>}
      </form>
    </Modal>
  );
}

export function LinkDialog({
  crate,
  apps,
  onClose,
  pending,
  error,
  onSubmit,
}: {
  crate: CrateRow | null;
  apps: AppRef[];
  onClose: () => void;
  pending: boolean;
  error: unknown;
  onSubmit: (v: { app: string; envPrefix?: string }) => void;
}) {
  const linked = new Set((crate?.links ?? []).map((l) => l.app));
  const free = apps.filter((a) => !linked.has(a.slug) && !a.managed);
  const [app, setApp] = useState("");
  const [prefix, setPrefix] = useState("");
  const chosen = app || free[0]?.slug || "";
  const prefixErr = prefix ? prefixProblem(prefix) : null;
  const valid = !!chosen && !prefixErr;
  const submit = () =>
    valid && !pending && onSubmit({ app: chosen, envPrefix: prefix || undefined });
  return (
    <Modal
      open={!!crate}
      onOpenChange={(o) => !o && onClose()}
      title={`Link ${crate?.name ?? "the crate"} to an app`}
      description="The app gets six S3 variables at its next deploy. Its key opens this crate only."
      footer={
        <>
          <Btn onClick={onClose}>Cancel</Btn>
          <Btn kind="primary" loading={pending} disabled={!valid} onClick={submit}>
            Link app
          </Btn>
        </>
      }
    >
      <form
        className="stack"
        style={{ gap: 14 }}
        onSubmit={(e) => {
          e.preventDefault();
          submit();
        }}
      >
        {free.length === 0 ? (
          <span className="muted sm">
            Every app in this project is linked already, or has its crates set by modulo.yml.
          </span>
        ) : (
          <>
            <Field label="App">
              <Select
                label="App"
                value={chosen}
                onValueChange={setApp}
                options={free.map((a) => ({ value: a.slug, label: a.name || a.slug }))}
              />
            </Field>
            <Field
              label="Variable prefix (optional)"
              hint={
                prefixErr ??
                "Leave empty for S3_. A second crate on the same app needs its own prefix."
              }
              error={!!prefixErr}
            >
              <TextInput
                mono
                value={prefix}
                placeholder="S3_"
                autoComplete="off"
                spellCheck={false}
                error={!!prefixErr}
                onChange={(e) => setPrefix(e.target.value.trim())}
              />
            </Field>
          </>
        )}
        {!!error && <Banner tone="bad">{crateErrorMessage(error)}</Banner>}
      </form>
    </Modal>
  );
}

export function UnlinkDialog({
  target,
  onClose,
  pending,
  error,
  onConfirm,
}: {
  target: { crate: string; app: string } | null;
  onClose: () => void;
  pending: boolean;
  error: unknown;
  onConfirm: () => void;
}) {
  return (
    <Modal
      open={!!target}
      onOpenChange={(o) => !o && onClose()}
      title={`Unlink ${target?.app ?? ""}?`}
      description="The app's key stops working at once. The files stay in the crate."
      footer={
        <>
          <Btn onClick={onClose}>Cancel</Btn>
          <Btn kind="danger" loading={pending} onClick={onConfirm}>
            Unlink
          </Btn>
        </>
      }
    >
      <div className="stack" style={{ gap: 12 }}>
        <p className="muted sm" style={{ margin: 0 }}>
          A running container that still has the old key gets access errors until it is redeployed
          without it.
        </p>
        {!!error && <Banner tone="bad">{crateErrorMessage(error)}</Banner>}
      </div>
    </Modal>
  );
}

export function RotateDialog({
  target,
  onClose,
  pending,
  error,
  onConfirm,
}: {
  target: { crate: string; app: string } | null;
  onClose: () => void;
  pending: boolean;
  error: unknown;
  onConfirm: () => void;
}) {
  return (
    <Modal
      open={!!target}
      onOpenChange={(o) => !o && onClose()}
      title={`Rotate the key of ${target?.app ?? ""}?`}
      description="A new key is made for this link. The app picks it up at its next deploy."
      footer={
        <>
          <Btn onClick={onClose}>Cancel</Btn>
          <Btn kind="primary" icon={<IconRefresh {...ico} />} loading={pending} onClick={onConfirm}>
            Rotate key
          </Btn>
        </>
      }
    >
      <div className="stack" style={{ gap: 12 }}>
        <p className="muted sm" style={{ margin: 0 }}>
          The old key keeps working until the app is redeployed, and for one hour at most. Redeploy
          the app after rotating.
        </p>
        {!!error && <Banner tone="bad">{crateErrorMessage(error)}</Banner>}
      </div>
    </Modal>
  );
}

export function DeleteCrateDialog({
  crate,
  onClose,
  pending,
  error,
  onConfirm,
}: {
  crate: CrateRow | null;
  onClose: () => void;
  pending: boolean;
  error: unknown;
  onConfirm: (confirm: string) => void;
}) {
  const [typed, setTyped] = useState("");
  return (
    <Modal
      open={!!crate}
      onOpenChange={(o) => !o && onClose()}
      title={`Delete ${crate?.name ?? ""}?`}
      description="This deletes every file in the crate and its keys. It can't be undone, and there is no backup to restore from."
      footer={
        <>
          <Btn onClick={onClose}>Cancel</Btn>
          <Btn
            kind="danger"
            icon={<IconTrash {...ico} />}
            loading={pending}
            disabled={!crate || typed !== crate.name}
            onClick={() => crate && onConfirm(typed)}
          >
            Delete crate
          </Btn>
        </>
      }
    >
      {crate && (
        <div className="stack" style={{ gap: 14 }}>
          <Banner tone="bad" icon={<IconAlertTriangle {...ico} />}>
            <b>The files are erased for good.</b> Apps linked to it lose access at once.
          </Banner>
          <div className="sm">
            <div className="label" style={{ marginBottom: 8 }}>
              Apps linked to it
            </div>
            {crate.links.length === 0 ? (
              <span className="muted">No app is linked to it.</span>
            ) : (
              <div className="stack" style={{ gap: 6 }}>
                {crate.links.map((l) => (
                  <div key={`${l.app}/${l.envPrefix}`} className="row">
                    <b>{l.app}</b>
                    <span className="mono muted">{l.envPrefix}*</span>
                  </div>
                ))}
              </div>
            )}
          </div>
          <Field label={`Type ${crate.name} to confirm`}>
            <TextInput
              mono
              autoFocus
              value={typed}
              autoComplete="off"
              spellCheck={false}
              onChange={(e) => setTyped(e.target.value)}
            />
          </Field>
          {!!error && <Banner tone="bad">{crateErrorMessage(error)}</Banner>}
        </div>
      )}
    </Modal>
  );
}
