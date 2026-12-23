import { IconRefresh } from "@tabler/icons-react";
import { useQuery } from "@tanstack/react-query";
import { Link } from "@tanstack/react-router";
import { useState } from "react";
import { ApEmpty, ApTable, ApTableSkeleton } from "../components/ApUi";
import { shortSha, spanLabel } from "../components/Build";
import { DeploymentStatus, triggerLabel, usePromote, useRedeploy } from "../components/Deployment";
import { Modal } from "../components/Dialog";
import { Gated } from "../components/Gated";
import { RequestedNotice } from "../components/Requested";
import { Btn, ErrorBanner, ico, PageHeader, Time } from "../components/ui";
import { useProjectAccess } from "../lib/access";
import { requestLabel } from "../lib/changes";
import { errorMessage } from "../lib/errors";
import { appQuery, deploymentsQuery } from "../lib/queries";
import { useTitle } from "../lib/title";

const COLS = [
  "Status",
  "Commit",
  { h: "Message", cls: "grow" },
  "Build",
  "Trigger",
  "When",
  { h: "", cls: "r" },
];

export function Deployments({ slug, app }: { slug: string; app: string }) {
  useTitle("Deployments");
  const access = useProjectAccess(slug);
  const detail = useQuery(appQuery(slug, app));
  const list = useQuery(deploymentsQuery(slug, app));
  const promote = usePromote(slug, app);
  const redeploy = useRedeploy(slug, app);
  const [target, setTarget] = useState<{ id: string; sha: string | null } | null>(null);
  const canDeploy = access.can("deploy.trigger");
  const approver = access.can("deploy.approve");
  const total = list.data?.deployments.length;

  return (
    <>
      <PageHeader
        label={total === undefined ? "deployments" : `${total} total`}
        title="Deployments"
        sub={
          <span>Only the newest live deployment serves traffic. Older ones can be promoted.</span>
        }
        acts={
          <Gated allowed={canDeploy} needs={access.needs("deploy.trigger")}>
            <Btn
              kind="primary"
              icon={<IconRefresh {...ico} />}
              disabled={!canDeploy || !detail.data?.liveUrl || detail.data.status !== "active"}
              loading={redeploy.isPending}
              onClick={() => redeploy.mutate()}
            >
              {requestLabel(approver, "Redeploy", "Request redeploy")}
            </Btn>
          </Gated>
        }
      />
      <RequestedNotice slug={slug} data={redeploy.data ?? promote.data} />
      {redeploy.error && (
        <p className="ap-err" role="alert">
          {errorMessage(redeploy.error)}
        </p>
      )}
      <div className="rise ap-i1">
        {list.error ? (
          <ErrorBanner error={list.error} retry={() => void list.refetch()} />
        ) : list.isPending ? (
          <ApTableSkeleton cols={COLS} />
        ) : list.data.deployments.length === 0 ? (
          <ApEmpty title="No deployments yet">A deployment starts after a build succeeds.</ApEmpty>
        ) : (
          <ApTable cols={COLS} label="Deployments">
            {list.data.deployments.map((d) => {
              const canPromote = d.status === "superseded";
              return (
                <tr key={d.id} className="row-go">
                  <td>
                    <DeploymentStatus status={d.status} />
                  </td>
                  <td>
                    <Link
                      to="/projects/$slug/apps/$app/deployments/$id"
                      params={{ slug, app, id: d.id }}
                      className="sha"
                    >
                      {shortSha(d.commitSha)}
                    </Link>
                  </td>
                  <td className="trunc">
                    <Link
                      to="/projects/$slug/apps/$app/builds/$id"
                      params={{ slug, app, id: d.buildId }}
                      className="row-link"
                      aria-label={`Build logs for ${shortSha(d.commitSha)}`}
                    >
                      {d.commitMessage?.split("\n")[0] || "Build logs"}
                    </Link>
                  </td>
                  <td className="sm ap-num">{spanLabel(d.buildStartedAt, d.buildFinishedAt)}</td>
                  <td className="sm">
                    {triggerLabel(d.trigger)}
                    {d.requestedByLogin && ` · ${d.requestedByLogin}`}
                  </td>
                  <td className="sm">
                    <Time iso={d.createdAt} />
                  </td>
                  <td className="r">
                    {canPromote && (
                      <Gated allowed={canDeploy} needs={access.needs("deploy.trigger")}>
                        <span
                          title={
                            d.imageAvailable
                              ? undefined
                              : "This image was removed to save space. Rebuild this commit."
                          }
                        >
                          <Btn
                            size="sm"
                            disabled={!canDeploy || !d.imageAvailable}
                            onClick={() => setTarget({ id: d.id, sha: d.commitSha })}
                          >
                            {requestLabel(approver, "Promote", "Request rollback")}
                          </Btn>
                        </span>
                      </Gated>
                    )}
                  </td>
                </tr>
              );
            })}
          </ApTable>
        )}
      </div>
      <Modal
        open={target !== null}
        onOpenChange={(o) => {
          if (!o) {
            setTarget(null);
            promote.reset();
          }
        }}
        title={`${approver ? "Promote" : "Request a rollback to"} ${shortSha(target?.sha ?? null)}?`}
        description={
          <>
            Runs this image again with the <b>current</b> env vars. The version that is live now
            keeps serving until the new one is healthy. The release command is not run on a
            rollback. To put the database back too, use Restore on the{" "}
            <Link
              to="/projects/$slug/apps/$app/migrations"
              params={{ slug, app }}
              className="link-inline"
            >
              Migrations tab
            </Link>{" "}
            afterwards; it is a separate step.
            {!approver && " A project admin has to approve this first."}
          </>
        }
        footer={
          <>
            <Btn kind="ghost" onClick={() => setTarget(null)}>
              Cancel
            </Btn>
            <Btn
              kind="primary"
              loading={promote.isPending}
              onClick={() =>
                target &&
                promote.mutate(target.id, {
                  onSuccess: () => setTarget(null),
                })
              }
            >
              {requestLabel(approver, "Promote", "Request rollback")}
            </Btn>
          </>
        }
      >
        {promote.error && (
          <p className="ap-err" role="alert">
            {errorMessage(promote.error)}
          </p>
        )}
      </Modal>
    </>
  );
}
