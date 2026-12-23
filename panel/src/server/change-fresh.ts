import { and, eq, gt } from "drizzle-orm";
import { apps, type DB, deployments, type Tx } from "./db";

// Whether a build or redeploy request still means what it said when it was asked for.
// Approving an old one after something newer went live would put older code back, so:
//   redeploy: only while the deployment it was asked from is still the live one;
//   build:    only if no deployment went live after the request was created;
//   rollback: always allowed (going back is the point), but the page says it is older.
// The agent enforces the same at apply time; this is the panel's side, read inside the
// approve transaction and by the request page.

export type StaleReason = "live_changed" | "newer_live" | "source_gone" | "expired";

/** A waiting rollback or restore request older than this is closed rather than approved. */
export const RELEASE_REQUEST_TTL_MS = 24 * 60 * 60 * 1000;
export const isReleaseKind = (k: string) => k === "release_rollback" || k === "release_restore";

export type DeploymentInfo = {
  id: string;
  commitSha: string | null;
  commitMessage: string | null;
  createdAt: Date;
  liveAt: Date | null;
};

export type Freshness = {
  /** What runs now, or null when the app has nothing live. */
  live: DeploymentInfo | null;
  /** For a redeploy or rollback: the deployment it would run again. */
  source: DeploymentInfo | null;
  /** Set when the request can no longer be approved. */
  staleReason: StaleReason | null;
  /** Rollback only: the source is older than what is live. */
  olderThanLive: boolean;
};

type Req = {
  kind: string;
  appId: string | null;
  sourceDeploymentId: string | null;
  createdAt: Date;
};

const infoColumns = {
  id: deployments.id,
  commitSha: deployments.commitSha,
  commitMessage: deployments.commitMessage,
  createdAt: deployments.createdAt,
  liveAt: deployments.liveAt,
};

export const STALE_MESSAGE: Record<StaleReason, string> = {
  live_changed:
    "Something else went live after this redeploy was asked for. Approving it would put older code back, so it was closed. Ask again to redeploy what is live now.",
  newer_live:
    "A newer deployment went live after this build was asked for. Approving it would put older code back, so it was closed. Ask again to build the latest commit.",
  expired:
    "This request waited more than 24 hours, so it was closed. Things may have changed since: ask again.",
  source_gone: "The deployment this request was made from no longer exists, so it was closed.",
};

export async function requestFreshness(q: DB | Tx, r: Req): Promise<Freshness> {
  const out: Freshness = { live: null, source: null, staleReason: null, olderThanLive: false };
  if (isReleaseKind(r.kind)) {
    if (Date.now() - r.createdAt.getTime() > RELEASE_REQUEST_TTL_MS) out.staleReason = "expired";
    return out;
  }
  if (!r.appId || (r.kind !== "build" && r.kind !== "redeploy" && r.kind !== "rollback")) {
    return out;
  }
  const [app] = await q
    .select({ current: apps.currentDeploymentId })
    .from(apps)
    .where(eq(apps.id, r.appId));
  if (app?.current) {
    const [live] = await q
      .select(infoColumns)
      .from(deployments)
      .where(and(eq(deployments.id, app.current), eq(deployments.appId, r.appId)));
    out.live = live ?? null;
  }
  if (r.kind !== "build") {
    if (r.sourceDeploymentId) {
      const [src] = await q
        .select(infoColumns)
        .from(deployments)
        .where(and(eq(deployments.id, r.sourceDeploymentId), eq(deployments.appId, r.appId)));
      out.source = src ?? null;
    }
    if (!out.source) out.staleReason = "source_gone";
  }
  if (r.kind === "redeploy" && !out.staleReason) {
    if (!out.live || out.live.id !== r.sourceDeploymentId) out.staleReason = "live_changed";
  }
  if (r.kind === "rollback" && out.live && out.source && out.source.id !== out.live.id) {
    out.olderThanLive = out.source.createdAt < out.live.createdAt;
  }
  if (r.kind === "build") {
    const [newer] = await q
      .select({ id: deployments.id })
      .from(deployments)
      .where(and(eq(deployments.appId, r.appId), gt(deployments.liveAt, r.createdAt)))
      .limit(1);
    if (newer) out.staleReason = "newer_live";
  }
  return out;
}
