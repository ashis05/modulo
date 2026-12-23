import { createHash } from "node:crypto";
import { and, count, eq, inArray, isNull, sql } from "drizzle-orm";
import type { BuildPayload, DeployPayload, PlanItem } from "../shared/contracts";
import { lockAppQueue } from "./app-lock";
import { audit } from "./audit";
import { builds, changeRequests, deployments, jobs, releaseRuns, type Tx } from "./db";
import { type Actor, can } from "./permissions";
import { ApiError } from "./rules";

// THE gate for everything that makes a build or a deployment.
// Someone with deploy.approve deploys directly. Someone with only deploy.trigger
// creates a change request and nothing else: no build, no deployment, no job.
//
// Every insert into `builds` or `deployments`, and every `build` or `deploy` job,
// lives in this file (tests/deploy-gate-scan.test.ts fails if one appears
// elsewhere), so a new entry point has to come through gatedDeploy().
// change_apply, in the agent, is the only other code that creates them.

export const MAX_PENDING_PER_USER = 10;
export const MAX_PENDING_PER_PROJECT = 50;

const SHA = /^[0-9a-f]{40}$/;

// Lowercase hex SHA-256 of kind, project_id, app_id, commit_sha (or empty) and
// source_deployment_id (or empty), joined by "\n", no trailing newline. The agent
// computes the same (contracts/testdata/change_request_hash.json is the shared vector).
export function requestPlanHash(o: {
  kind: "build" | "redeploy" | "rollback";
  projectId: string;
  appId: string;
  commitSha: string | null;
  sourceDeploymentId: string | null;
}): string {
  return createHash("sha256")
    .update(
      [o.kind, o.projectId, o.appId, o.commitSha ?? "", o.sourceDeploymentId ?? ""].join("\n"),
    )
    .digest("hex");
}

export type DeploySource = {
  id: string;
  buildId: string;
  imageRef: string;
  commitSha: string | null;
  commitMessage: string | null;
};

export type DeploySpec =
  | {
      kind: "build";
      // The commit: a build being repeated, or the branch head resolved at request
      // time. Null only for a direct build, which the agent resolves when it runs.
      sha: string | null;
      message: string | null;
    }
  | { kind: "redeploy" | "rollback"; source: DeploySource };

export type GateResult =
  | { mode: "direct"; id: string }
  | { mode: "requested"; changeId: string; created: boolean };

// Asked before the transaction, only to decide whether the route has to look up
// the branch head. gatedDeploy() decides again, inside the transaction.
export async function needsApproval(
  q: Tx | Parameters<typeof can>[0],
  actor: Actor,
  projectId: string,
) {
  return !(await can(q, actor, projectId, "deploy.approve"));
}

export async function gatedDeploy(
  tx: Tx,
  o: {
    actor: Actor;
    project: { id: string; slug: string };
    app: { id: string; slug: string };
    spec: DeploySpec;
  },
): Promise<GateResult> {
  const { actor, project, app, spec } = o;
  // Same lock as the release actions, so a deploy and a rollback/restore are never queued in
  // the same window. Taken before the change:<project> lock of requestDeploy().
  await lockAppQueue(tx, app.id);
  if (await can(tx, actor, project.id, "deploy.approve")) {
    // A running rollback or restore owns the app; the agent refuses a deploy then anyway.
    const [act] = await tx
      .select({ id: releaseRuns.id })
      .from(releaseRuns)
      .where(
        and(
          eq(releaseRuns.appId, app.id),
          sql`${releaseRuns.kind} <> 'release'`,
          inArray(releaseRuns.status, ["queued", "running"]),
        ),
      )
      .limit(1);
    if (act) throw new ApiError(409, "action_in_progress");
    return { mode: "direct", id: await directDeploy(tx, o) };
  }
  return requestDeploy(tx, o);
}

async function directDeploy(
  tx: Tx,
  o: { actor: Actor; project: { id: string }; app: { id: string }; spec: DeploySpec },
): Promise<string> {
  const { actor, project, app, spec } = o;
  if (spec.kind === "build") {
    const [b] = await tx
      .insert(builds)
      .values({ appId: app.id, commitSha: spec.sha, trigger: "manual", requestedBy: actor.id })
      .returning({ id: builds.id });
    if (!b) throw new Error("build insert returned no row");
    const payload: BuildPayload = { build_id: b.id };
    await tx
      .insert(jobs)
      .values({ type: "build", payload, projectId: project.id, requestedBy: actor.id });
    return b.id;
  }
  const [d] = await tx
    .insert(deployments)
    .values({
      appId: app.id,
      buildId: spec.source.buildId,
      trigger: spec.kind,
      imageRef: spec.source.imageRef,
      commitSha: spec.source.commitSha,
      commitMessage: spec.source.commitMessage,
      requestedBy: actor.id,
    })
    .returning({ id: deployments.id });
  if (!d) throw new Error("deployment insert returned no row");
  const payload: DeployPayload = { deployment_id: d.id };
  await tx
    .insert(jobs)
    .values({ type: "deploy", payload, projectId: project.id, requestedBy: actor.id });
  return d.id;
}

async function requestDeploy(
  tx: Tx,
  o: {
    actor: Actor;
    project: { id: string; slug: string };
    app: { id: string; slug: string };
    spec: DeploySpec;
  },
): Promise<GateResult> {
  const { actor, project, app, spec } = o;
  const commitSha =
    spec.kind === "build"
      ? spec.sha
      : spec.source.commitSha && SHA.test(spec.source.commitSha)
        ? spec.source.commitSha
        : null;
  // Approval is for a commit, so a build request must name one.
  if (spec.kind === "build" && !commitSha) throw new ApiError(409, "commit_unresolved");
  const sourceDeploymentId = spec.kind === "build" ? null : spec.source.id;
  const message =
    (spec.kind === "build" ? spec.message : spec.source.commitMessage)?.slice(0, 500) ?? null;

  // One writer at a time per project, so "identical pending request" and the caps
  // (per person and per project, across apps) cannot be raced past.
  await tx.execute(
    sql`select pg_advisory_xact_lock(hashtextextended(${`change:${project.id}`}, 0))`,
  );

  const [same] = await tx
    .select({ id: changeRequests.id })
    .from(changeRequests)
    .where(
      and(
        eq(changeRequests.projectId, project.id),
        eq(changeRequests.appId, app.id),
        eq(changeRequests.kind, spec.kind),
        eq(changeRequests.status, "pending"),
        commitSha ? eq(changeRequests.commitSha, commitSha) : isNull(changeRequests.commitSha),
        sourceDeploymentId
          ? eq(changeRequests.sourceDeploymentId, sourceDeploymentId)
          : isNull(changeRequests.sourceDeploymentId),
      ),
    )
    .limit(1);
  if (same) return { mode: "requested", changeId: same.id, created: false };

  const [mine] = await tx
    .select({ n: count() })
    .from(changeRequests)
    .where(
      and(
        eq(changeRequests.projectId, project.id),
        eq(changeRequests.status, "pending"),
        eq(changeRequests.requestedBy, actor.id),
      ),
    );
  const [all] = await tx
    .select({ n: count() })
    .from(changeRequests)
    .where(and(eq(changeRequests.projectId, project.id), eq(changeRequests.status, "pending")));
  if ((mine?.n ?? 0) >= MAX_PENDING_PER_USER || (all?.n ?? 0) >= MAX_PENDING_PER_PROJECT) {
    throw new ApiError(429, "too_many_pending_requests");
  }

  const plan: PlanItem[] = [{ type: "app_deploy", app: app.slug }];
  const [row] = await tx
    .insert(changeRequests)
    .values({
      projectId: project.id,
      kind: spec.kind,
      appId: app.id,
      commitSha,
      commitMessage: message,
      sourceDeploymentId,
      requestedBy: actor.id,
      plan,
      planHash: requestPlanHash({
        kind: spec.kind,
        projectId: project.id,
        appId: app.id,
        commitSha,
        sourceDeploymentId,
      }),
    })
    .returning({ id: changeRequests.id });
  if (!row) throw new Error("change request insert returned no row");
  await audit(tx, {
    actorId: actor.id,
    projectId: project.id,
    action: "change.request",
    target: app.slug,
    metadata: { changeId: row.id, kind: spec.kind, commit: commitSha },
  });
  return { mode: "requested", changeId: row.id, created: true };
}
