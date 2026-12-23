import { IconAlertTriangle, IconApps, IconBucket, IconLock } from "@tabler/icons-react";
import { Link } from "@tanstack/react-router";
import { formatMb, formatSize, usagePct } from "../lib/crates";
import type { CrateRow } from "../lib/queries";
import { Meter } from "./DatabaseCard";
import { Banner, cx, ico, Tag } from "./ui";

// What the caller may do. It only drives which controls show; the API decides.
export type CratePerms = {
  view: boolean;
  browse: boolean; // developer: file list, preview, download
  upload: boolean; // upload and new folder
  delObject: boolean; // delete files and folders
  add: boolean;
  link: boolean;
  rotate: boolean; // admin
  quota: boolean; // admin
  del: boolean; // owner
  redeploy: boolean;
  needs: (action: string) => string | undefined;
};

const PILL: Record<string, { cls: string; label: string }> = {
  creating: { cls: "building", label: "creating" },
  ready: { cls: "ready", label: "ready" },
  error: { cls: "failed", label: "error" },
  deleting: { cls: "cancelled", label: "deleting" },
};

export function CratePill({ status }: { status: string }) {
  const s = PILL[status] ?? { cls: "queued", label: status };
  return (
    <span className={cx("pill", "st", s.cls)}>
      <i aria-hidden="true" />
      {s.label}
    </span>
  );
}

export function CrateCard({
  slug,
  crate,
  perms,
}: {
  slug: string;
  crate: CrateRow;
  perms: CratePerms;
}) {
  const pct = usagePct(crate.bytesUsed, crate.quotaMb);
  const ready = crate.status === "ready";
  const stale = crate.links.filter((l) => l.needsRedeploy);
  return (
    <div className="card dbc" data-testid={`crate-${crate.name}`}>
      <div className="top">
        <div className="dbc-id">
          <div className="nm mono">
            <IconBucket {...ico} />
            {crate.name}
          </div>
          <div className="meta">
            {formatMb(crate.quotaMb)} quota · private to this project
            {crate.objectsUsed !== null ? ` · ${crate.objectsUsed} files` : ""}
          </div>
        </div>
        <CratePill status={crate.status} />
      </div>
      {crate.createdVia === "modulo_yml" && (
        <div className="dbc-tags">
          <Tag>created by modulo.yml{crate.sourceApp ? ` from ${crate.sourceApp}` : ""}</Tag>
        </div>
      )}
      <div className="dbc-body">
        {crate.status === "error" && (
          <Banner tone="bad" icon={<IconAlertTriangle {...ico} />}>
            <b>Couldn't be set up.</b> {crate.error ?? "Open it and retry, or ask an admin."}
          </Banner>
        )}
        {crate.overQuota && (
          <Banner tone="bad" icon={<IconLock {...ico} />}>
            <b>Over quota.</b> New uploads are refused until files are deleted or an admin raises
            the quota.
          </Banner>
        )}
        {!crate.overQuota && pct !== null && pct >= 80 && ready && (
          <Banner tone="run" icon={<IconAlertTriangle {...ico} />}>
            <b>Near quota.</b> {formatSize(crate.bytesUsed ?? 0)} of {formatMb(crate.quotaMb)} used.
          </Banner>
        )}
        {crate.status === "creating" ? (
          <div className="row sm muted dbc-creating">
            <span className="st building only">
              <i aria-hidden="true" />
            </span>
            Creating the bucket. This takes a few seconds.
          </div>
        ) : (
          <div>
            <div className="label dbc-lbl">Linked apps</div>
            {crate.links.length === 0 ? (
              <span className="muted sm">Not linked to any app.</span>
            ) : (
              <div className="stack dbc-links">
                {crate.links.map((l) => (
                  <div key={`${l.app}/${l.envPrefix}`} className="row sm wrap">
                    <IconApps {...ico} />
                    <b>{l.app}</b>
                    <span className="muted">gets</span>
                    <span className="mono">{l.envPrefix}*</span>
                    <span className="sp" />
                    {l.status === "pending" && <Tag>linking</Tag>}
                    {l.status === "revoking" && <Tag>unlinking</Tag>}
                    {l.status === "failed" && <Tag tone="bad">failed</Tag>}
                    {l.needsRedeploy && <Tag>needs redeploy</Tag>}
                  </div>
                ))}
              </div>
            )}
          </div>
        )}
        {pct !== null && crate.status !== "creating" && (
          <div className="dbc-gap">
            <Meter
              pct={pct}
              label={`${formatSize(crate.bytesUsed ?? 0)} of ${formatMb(crate.quotaMb)}`}
            />
          </div>
        )}
        {stale.length > 0 && ready && (
          <p className="muted sm" style={{ margin: 0 }}>
            {stale.map((l) => l.app).join(", ")} must be redeployed to use the current keys.
          </p>
        )}
      </div>
      <div className="dbc-foot row">
        <Link
          to="/projects/$slug/crates/$crate"
          params={{ slug, crate: crate.name }}
          className="btn sm"
        >
          <IconBucket {...ico} />
          Open
        </Link>
      </div>
    </div>
  );
}
