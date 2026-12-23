import { and, inArray, isNull, max, or } from "drizzle-orm";
import { appHostFor } from "../shared/hostname";
import { instance } from "./config";
import { bucketLinks, db, deployments, envVars } from "./db";

// Live URL, current deployment and "needs redeploy" for a set of apps. Kept
// out of routes/apps.ts so that file and routes/deployments.ts don't import
// each other.

export const appDomain = () => instance().appDomain;

// The address an app is served at (APP_HOST_TEMPLATE).
export const defaultHost = (slug: string) =>
  appHostFor(instance().appHostTemplate, slug, instance().appDomain);

type AppRef = { id: string; slug: string; projectId: string; currentDeploymentId: string | null };

export const deploymentColumns = {
  id: deployments.id,
  buildId: deployments.buildId,
  trigger: deployments.trigger,
  status: deployments.status,
  commitSha: deployments.commitSha,
  commitMessage: deployments.commitMessage,
  error: deployments.error,
  createdAt: deployments.createdAt,
  startedAt: deployments.startedAt,
  liveAt: deployments.liveAt,
  finishedAt: deployments.finishedAt,
};

export async function liveInfo<T extends AppRef>(rows: T[]) {
  const ids = rows.map((r) => r.currentDeploymentId).filter((x): x is string => !!x);
  const current = ids.length
    ? await db().select(deploymentColumns).from(deployments).where(inArray(deployments.id, ids))
    : [];
  // Latest env change per app and per project. Only the timestamp is read;
  // sealed values never leave the database.
  const appIds = rows.map((r) => r.id);
  const projectIds = [...new Set(rows.map((r) => r.projectId))];
  const changes = rows.length
    ? await db()
        .select({ appId: envVars.appId, projectId: envVars.projectId, at: max(envVars.updatedAt) })
        .from(envVars)
        .where(
          or(
            inArray(envVars.appId, appIds),
            and(isNull(envVars.appId), inArray(envVars.projectId, projectIds)),
          ),
        )
        .groupBy(envVars.appId, envVars.projectId)
    : [];
  // A crate link that changed (linked, re-prefixed, rotated or unlinked) also
  // means the live container is out of date. Only timestamps; no key or secret is read.
  const linkChanges = rows.length
    ? await db()
        .select({ appId: bucketLinks.appId, at: max(bucketLinks.updatedAt) })
        .from(bucketLinks)
        .where(
          and(
            inArray(bucketLinks.appId, appIds),
            inArray(bucketLinks.status, ["ready", "revoking"]),
          ),
        )
        .groupBy(bucketLinks.appId)
    : [];
  return rows.map((r) => {
    const cur = current.find((d) => d.id === r.currentDeploymentId) ?? null;
    const since = cur ? (cur.startedAt ?? cur.createdAt) : null;
    const latest = [
      ...changes
        .filter((c) => c.appId === r.id || (c.appId === null && c.projectId === r.projectId))
        .map((c) => c.at),
      ...linkChanges.filter((l) => l.appId === r.id).map((l) => l.at),
    ]
      .filter((d): d is Date => !!d)
      .sort((a, b) => b.getTime() - a.getTime())[0];
    return {
      ...r,
      liveUrl: cur?.status === "live" ? `https://${defaultHost(r.slug)}` : null,
      currentDeployment: cur,
      needsRedeploy: !!(since && latest && latest > since),
    };
  });
}
