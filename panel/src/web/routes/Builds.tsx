import { IconHammer, IconPlayerStop } from "@tabler/icons-react";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { Link } from "@tanstack/react-router";
import { useState } from "react";
import { ApEmpty, ApTable, ApTableSkeleton } from "../components/ApUi";
import { BuildStatus, shortSha, spanLabel } from "../components/Build";
import { Modal } from "../components/Dialog";
import { Gated } from "../components/Gated";
import { RequestedNotice } from "../components/Requested";
import { useToast } from "../components/Toast";
import { Btn, ErrorBanner, ico, PageHeader, Time } from "../components/ui";
import { useProjectAccess } from "../lib/access";
import { api, unwrap } from "../lib/api";
import { requestLabel } from "../lib/changes";
import { ApiFailure, errorMessage } from "../lib/errors";
import { appQuery, buildsQuery, isActive } from "../lib/queries";
import { useTitle } from "../lib/title";
import { useBuildAgain } from "./AppDetail";

/** Stops a queued or running build. A 409 means it already ended: say so and refresh. */
export function useStopBuild(slug: string, app: string) {
  const qc = useQueryClient();
  const toast = useToast();
  const refresh = () => qc.invalidateQueries({ queryKey: ["project", slug, "apps", app] });
  return useMutation({
    mutationFn: (id: string) =>
      unwrap(
        api.projects[":slug"].apps[":app"].builds[":id"].cancel.$post({ param: { slug, app, id } }),
      ),
    onSuccess: async (r) => {
      await refresh();
      toast(r.stopping ? "Stopping the build" : "Build stopped");
    },
    onError: async (e) => {
      if (e instanceof ApiFailure && e.code === "not_running") {
        await refresh();
        toast("That build had already finished");
      }
    },
  });
}

/** The confirm for Stop. One dialog per page; `target` is the build being stopped. */
export function StopBuildDialog({
  target,
  onClose,
  stop,
}: {
  target: { id: string; sha: string | null } | null;
  onClose: () => void;
  stop: ReturnType<typeof useStopBuild>;
}) {
  const close = () => {
    onClose();
    stop.reset();
  };
  return (
    <Modal
      open={target !== null}
      onOpenChange={(o) => {
        if (!o) close();
      }}
      title={`Stop build ${shortSha(target?.sha ?? null)}?`}
      description={
        <>
          The build ends and its log keeps what it has so far. The version that is live now keeps
          serving, and nothing new is deployed from this build.
        </>
      }
      footer={
        <>
          <Btn kind="ghost" onClick={close}>
            Keep building
          </Btn>
          <Btn
            kind="danger"
            loading={stop.isPending}
            onClick={() => target && stop.mutate(target.id, { onSuccess: close, onError: close })}
          >
            Stop build
          </Btn>
        </>
      }
    >
      {stop.error && !(stop.error instanceof ApiFailure && stop.error.code === "not_running") && (
        <p className="ap-err" role="alert">
          {errorMessage(stop.error)}
        </p>
      )}
    </Modal>
  );
}

const COLS = [
  "Status",
  "Commit",
  { h: "Message", cls: "grow" },
  "Trigger",
  { h: "Took", cls: "hide-narrow" },
  "When",
  { h: "", cls: "r" },
];

export function Builds({ slug, app }: { slug: string; app: string }) {
  useTitle("Builds");
  const access = useProjectAccess(slug);
  const detail = useQuery(appQuery(slug, app));
  const list = useQuery(buildsQuery(slug, app));
  const again = useBuildAgain(slug, app);
  const stop = useStopBuild(slug, app);
  const [target, setTarget] = useState<{ id: string; sha: string | null } | null>(null);
  const canBuild = access.can("deploy.trigger");
  const approver = access.can("deploy.approve");
  const total = list.data?.builds.length;
  const branch = detail.data?.productionBranch;

  return (
    <>
      <PageHeader
        label={total === undefined ? "builds" : `${total} shown`}
        title="Builds"
        sub={
          <span>
            {approver
              ? `Start builds the latest commit${branch ? ` of ${branch}` : ""} and deploys it when it succeeds.`
              : `Request build asks a project admin to build the latest commit${branch ? ` of ${branch}` : ""}. Once approved it deploys when it succeeds.`}
          </span>
        }
        acts={
          <Gated allowed={canBuild} needs={access.needs("deploy.trigger")}>
            <Btn
              kind="primary"
              icon={<IconHammer {...ico} />}
              disabled={!canBuild || detail.data?.status === "deleting"}
              loading={again.isPending}
              onClick={() => again.mutate(undefined)}
            >
              {requestLabel(approver, "Start build", "Request build")}
            </Btn>
          </Gated>
        }
      />
      <RequestedNotice slug={slug} data={again.data} />
      {again.error && (
        <p className="ap-err" role="alert">
          {errorMessage(again.error)}
        </p>
      )}
      <div className="rise ap-i1">
        {list.error ? (
          <ErrorBanner error={list.error} retry={() => void list.refetch()} />
        ) : list.isPending ? (
          <ApTableSkeleton cols={COLS} />
        ) : list.data.builds.length === 0 ? (
          <ApEmpty title="No builds yet">
            Push a commit, or start a build here, and it shows up in this list.
          </ApEmpty>
        ) : (
          <ApTable cols={COLS} label="Builds">
            {list.data.builds.map((b) => (
              <tr key={b.id} className="row-go">
                <td>
                  <BuildStatus status={b.status} stopping={b.cancelRequested} />
                </td>
                <td>
                  <Link
                    to="/projects/$slug/apps/$app/builds/$id"
                    params={{ slug, app, id: b.id }}
                    className="sha"
                  >
                    {shortSha(b.commitSha)}
                  </Link>
                </td>
                <td className="trunc">
                  <Link
                    to="/projects/$slug/apps/$app/builds/$id"
                    params={{ slug, app, id: b.id }}
                    className="row-link"
                    aria-label={`Build log for ${shortSha(b.commitSha)}`}
                  >
                    {b.commitMessage?.split("\n")[0] || "Build log"}
                  </Link>
                </td>
                <td className="sm">
                  {b.trigger === "push" ? "Push" : "Manual"}
                  {b.requestedByLogin && ` · ${b.requestedByLogin}`}
                </td>
                <td className="sm ap-num hide-narrow">{spanLabel(b.startedAt, b.finishedAt)}</td>
                <td className="sm">
                  <Time iso={b.createdAt} />
                </td>
                <td className="r">
                  {isActive(b.status) && !b.cancelRequested && (
                    <Gated allowed={approver} needs={access.needs("deploy.approve")}>
                      <Btn
                        size="sm"
                        icon={<IconPlayerStop {...ico} />}
                        disabled={!approver}
                        onClick={() => setTarget({ id: b.id, sha: b.commitSha })}
                      >
                        Stop
                      </Btn>
                    </Gated>
                  )}
                </td>
              </tr>
            ))}
          </ApTable>
        )}
      </div>
      <StopBuildDialog target={target} onClose={() => setTarget(null)} stop={stop} />
    </>
  );
}
