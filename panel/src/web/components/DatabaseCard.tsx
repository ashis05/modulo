import {
  IconAlertTriangle,
  IconApps,
  IconCircleX,
  IconDatabase,
  IconEyeOff,
  IconKey,
  IconLock,
  IconRefresh,
  IconStack2,
  IconTrash,
} from "@tabler/icons-react";
import { Link } from "@tanstack/react-router";
import { deleteBlockedText } from "../lib/backups";
import { widthPct } from "../lib/cssom";
import type { DatabaseRow } from "../lib/queries";
import { Gated } from "./Gated";
import { Banner, Btn, cx, ico, Tag } from "./ui";

// What the caller may do. It only drives which buttons show; the API decides.
export type DbPerms = {
  read: boolean;
  add: boolean;
  link: boolean;
  restart: boolean;
  rotate: boolean;
  del: boolean;
  skipFinal: boolean; // backup.manage: may delete without the final backup
  redeploy: boolean;
  /** deploy.approve: others only file a request when they redeploy. */
  approve?: boolean;
  needs: (action: string) => string | undefined;
};

export const urlVar = (kind: string) => (kind === "redis" ? "REDIS_URL" : "DATABASE_URL");

export function fmtBytes(n: number): string {
  const mb = n / (1024 * 1024);
  if (mb >= 1024) return `${(mb / 1024).toFixed(mb >= 10 * 1024 ? 0 : 1)} GB`;
  return `${Math.round(mb)} MB`;
}

export function fmtMb(mb: number): string {
  return mb >= 1024 ? `${+(mb / 1024).toFixed(1)} GB` : `${mb} MB`;
}

// Size against quota, as a whole percent. Null until the usage job has measured.
export function quotaPct(d: Pick<DatabaseRow, "volumeBytes" | "quotaMb">): number | null {
  if (d.volumeBytes === null || d.quotaMb <= 0) return null;
  return Math.round((d.volumeBytes / (d.quotaMb * 1024 * 1024)) * 100);
}

const PILL: Record<string, { cls: string; label: string }> = {
  creating: { cls: "building", label: "starting" },
  ready: { cls: "ready", label: "running" },
  restarting: { cls: "building", label: "restarting" },
  renaming: { cls: "building", label: "moving" },
  error: { cls: "failed", label: "error" },
  deleting: { cls: "cancelled", label: "deleting" },
};

export function DbPill({ status }: { status: string }) {
  const s = PILL[status] ?? { cls: "queued", label: status };
  return (
    <span className={cx("pill", "st", s.cls)}>
      <i aria-hidden="true" />
      {s.label}
    </span>
  );
}

export function Meter({ pct, label }: { pct: number; label: string }) {
  return (
    <div className="meter">
      <div className="row sm meter-head">
        <span className="muted">Size against quota</span>
        <span className="mono">{label}</span>
      </div>
      <div
        className={cx("bar-m", pct >= 100 ? "bad" : pct >= 80 && "warn")}
        role="progressbar"
        aria-label="Size against quota"
        aria-valuemin={0}
        aria-valuemax={100}
        aria-valuenow={Math.min(pct, 100)}
      >
        <i ref={widthPct(pct)} />
      </div>
    </div>
  );
}

export const VOLUME_MISSING = "The data volume is missing.";

export function DatabaseCard({
  slug,
  db,
  perms,
  onLink,
  onRestart,
  onRotate,
  onDelete,
  onRetry,
  retrying,
  onRedeploy,
  redeploying,
  managedApps,
}: {
  slug: string;
  db: DatabaseRow;
  /** Apps whose modulo.yml owns their database links. */
  managedApps?: ReadonlySet<string>;
  perms: DbPerms;
  onLink: () => void;
  onRestart: () => void;
  onRotate: () => void;
  onDelete: () => void;
  onRetry: () => void;
  retrying?: boolean;
  onRedeploy: () => void;
  redeploying?: boolean;
}) {
  const redis = db.kind === "redis";
  const pct = quotaPct(db);
  const missing = db.health === "missing";
  const live = db.status === "ready" || db.status === "restarting" || db.status === "renaming";
  const stale = db.links.filter((l) => l.needsRedeploy);
  const busy =
    db.status === "creating" ||
    db.status === "deleting" ||
    db.status === "restarting" ||
    db.status === "renaming";
  const showActions =
    !busy && (perms.read || perms.add || perms.link || perms.restart || perms.rotate || perms.del);
  const canRetry = db.status === "error" && !missing;

  return (
    <div className="card dbc" data-testid={`db-${db.name}`}>
      <div className="top">
        <div className="dbc-id">
          <div className="nm mono">
            <IconDatabase {...ico} />
            {db.name}
          </div>
          <div className="meta">
            {db.kind} {db.version} · internal only · {fmtMb(db.memoryMb)} memory limit
          </div>
        </div>
        <DbPill status={db.status} />
      </div>
      {(db.readOnlyGuard || db.createdVia === "modulo_yml") && (
        <div className="dbc-tags">
          {db.readOnlyGuard && <Tag tone="bad">read-only</Tag>}
          {db.createdVia === "modulo_yml" && (
            <Tag>created by modulo.yml{db.sourceApp ? ` from ${db.sourceApp}` : ""}</Tag>
          )}
        </div>
      )}
      <div className="dbc-body">
        {db.rotationPending && (
          <Banner tone="info">
            <b>Password rotation in progress.</b> The new password is saved and is being applied.
          </Banner>
        )}
        {!!db.deleteBlockedCode && db.status !== "deleting" && (
          <Banner tone="bad" icon={<IconAlertTriangle {...ico} />}>
            {deleteBlockedText(db.deleteBlockedCode)}
          </Banner>
        )}
        {db.status === "error" && (
          <Banner tone="bad" icon={<IconCircleX {...ico} />}>
            {missing ? (
              <>
                <b>{VOLUME_MISSING}</b> modulo does not recreate an empty database, because that
                would hide lost data. Ask an admin.
              </>
            ) : (
              <>
                <b>Couldn't start.</b> {db.error ?? "Retry once. If it fails again, ask an admin."}
              </>
            )}
          </Banner>
        )}
        {db.readOnlyGuard && (
          <Banner tone="bad" icon={<IconLock {...ico} />}>
            <b>Writes are blocked.</b> This database is at {pct ?? 120}% of its quota. Delete data
            or ask an admin to raise the quota. This is a soft guard: it stops accidents, not a
            determined session.
          </Banner>
        )}
        {!db.readOnlyGuard && pct !== null && pct >= 80 && live && (
          <Banner tone="run" icon={<IconAlertTriangle {...ico} />}>
            <b>{pct >= 100 ? "Over quota." : "Near quota."}</b> {fmtBytes(db.volumeBytes ?? 0)} of{" "}
            {fmtMb(db.quotaMb)} used.{" "}
            {redis
              ? "Redis may start refusing writes."
              : "At 100% apps keep working. At 120% writes are blocked."}
          </Banner>
        )}

        {db.status === "creating" ? (
          <div className="row sm muted dbc-creating">
            <span className="st building only">
              <i aria-hidden="true" />
            </span>
            Creating the volume and starting {redis ? "Redis" : "Postgres"}. This takes about 10
            seconds.
          </div>
        ) : (
          <div className="dbc-cols">
            <dl className="kv">
              <dt>Host</dt>
              <dd className="mono">
                {db.name}:{redis ? 6379 : 5432}
              </dd>
              {!redis && (
                <>
                  <dt>Database</dt>
                  <dd className="mono">app</dd>
                </>
              )}
              <dt>User</dt>
              <dd className="mono">{redis ? "default" : "app"}</dd>
              <dt>Password</dt>
              <dd className="muted row">
                <IconEyeOff {...ico} />
                Write-only, included in {urlVar(db.kind)}
              </dd>
            </dl>
            <div>
              <div className="label dbc-lbl">Linked apps</div>
              {db.links.length === 0 ? (
                <span className="muted sm">Not linked to any app.</span>
              ) : (
                <div className="stack dbc-links">
                  {db.links.map((l) => (
                    <div key={l.app} className="row sm wrap">
                      <IconApps {...ico} />
                      <b>{l.app}</b>
                      <span className="muted">gets</span>
                      <span className="mono">{l.envKey}</span>
                      <span className="sp" />
                      {managedApps?.has(l.app) && <Tag>Managed by modulo.yml</Tag>}
                      {l.needsRedeploy && <Tag>needs redeploy</Tag>}
                    </div>
                  ))}
                </div>
              )}
            </div>
          </div>
        )}

        {pct !== null && db.status !== "creating" && (
          <div className="dbc-gap">
            <Meter pct={pct} label={`${fmtBytes(db.volumeBytes ?? 0)} of ${fmtMb(db.quotaMb)}`} />
          </div>
        )}

        {stale.length > 0 && live && (
          <div className="dbc-gap">
            <Banner
              tone="info"
              acts={
                perms.redeploy && (
                  <Btn
                    kind="primary"
                    size="sm"
                    loading={redeploying}
                    onClick={onRedeploy}
                    aria-label={`Redeploy linked apps of ${db.name}`}
                  >
                    {perms.approve === false ? "Request redeploy" : "Redeploy linked apps"}
                  </Btn>
                )
              }
            >
              {stale.length} linked {stale.length === 1 ? "app needs" : "apps need"} a redeploy to
              receive{" "}
              <span className="mono">{[...new Set(stale.map((l) => l.envKey))].join(", ")}</span>.
            </Banner>
          </div>
        )}

        {showActions && (
          <div className="row wrap foot dbc-foot">
            {canRetry && (
              <Gated allowed={perms.add} needs={perms.needs("database.add")}>
                <Btn
                  kind="primary"
                  size="sm"
                  icon={<IconRefresh {...ico} />}
                  disabled={!perms.add}
                  loading={retrying}
                  onClick={onRetry}
                >
                  Retry
                </Btn>
              </Gated>
            )}
            {db.status === "ready" && (
              <>
                {perms.read && (
                  <Link
                    to="/projects/$slug/databases/$db"
                    params={{ slug, db: db.name }}
                    className="btn sm"
                  >
                    <IconStack2 {...ico} />
                    Open
                  </Link>
                )}
                <Gated allowed={perms.link} needs={perms.needs("database.link")}>
                  <Btn size="sm" disabled={!perms.link} onClick={onLink}>
                    Link apps
                  </Btn>
                </Gated>
                <Gated allowed={perms.restart} needs={perms.needs("database.restart")}>
                  <Btn
                    size="sm"
                    icon={<IconRefresh {...ico} />}
                    disabled={!perms.restart}
                    onClick={onRestart}
                  >
                    Restart
                  </Btn>
                </Gated>
              </>
            )}
            {perms.rotate && (
              <Btn
                size="sm"
                icon={<IconKey {...ico} />}
                disabled={db.status !== "ready"}
                onClick={onRotate}
              >
                Rotate password
              </Btn>
            )}
            <span className="sp" />
            <Gated allowed={perms.del} needs={perms.needs("database.delete")}>
              <Btn
                kind="danger"
                size="sm"
                icon={<IconTrash {...ico} />}
                disabled={!perms.del}
                onClick={onDelete}
              >
                Delete
              </Btn>
            </Gated>
          </div>
        )}
      </div>
    </div>
  );
}
