import { IconPlayerStop } from "@tabler/icons-react";
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { useState } from "react";
import { ApBan } from "../components/ApUi";
import {
  BuildStatus,
  downloadLines,
  duration,
  LogPane,
  modeLabel,
  shortSha,
  useLogStream,
} from "../components/Build";
import { Gated } from "../components/Gated";
import { saveText } from "../components/obs/saveText";
import { RequestedNotice } from "../components/Requested";
import { Btn, ErrorBanner, ico, PageHeader, Time } from "../components/ui";
import { useProjectAccess } from "../lib/access";
import { requestLabel } from "../lib/changes";
import { buildQuery, isActive } from "../lib/queries";
import { useTitle } from "../lib/title";
import { useBuildAgain } from "./AppDetail";
import { StopBuildDialog, useStopBuild } from "./Builds";

const TRUNCATED = /^Log truncated after/;

export function BuildDetail({ slug, app, id }: { slug: string; app: string; id: string }) {
  const access = useProjectAccess(slug);
  const build = useQuery(buildQuery(slug, app, id));
  const qc = useQueryClient();
  const again = useBuildAgain(slug, app);
  const b = build.data;
  useTitle(b ? `Build ${shortSha(b.commitSha)}` : "Build");
  const canBuild = access.can("deploy.trigger");
  const approver = access.can("deploy.approve");
  const stop = useStopBuild(slug, app);
  const [confirmStop, setConfirmStop] = useState(false);

  const [onEnd] = useState(() => () => {
    void qc.invalidateQueries({ queryKey: ["project", slug, "apps", app] });
  });
  const log = useLogStream(`/api/projects/${slug}/apps/${app}/builds/${id}/logs`, onEnd);

  if (build.error) return <ErrorBanner error={build.error} retry={() => void build.refetch()} />;

  return (
    <>
      <PageHeader
        label={b?.mode ? modeLabel(b.mode) : "build"}
        title="Build logs"
        sub={
          b && (
            <>
              <BuildStatus status={b.status} stopping={b.cancelRequested} />
              <span className="ap-sm">
                build <span className="ap-mono">{shortSha(b.commitSha)}</span>
                {b.startedAt && <> · {duration(b.startedAt, b.finishedAt)}</>}
              </span>
              <span className="ap-sm">
                {b.trigger === "push" ? "Push" : "Manual"} ·{" "}
                <Time iso={b.startedAt ?? b.createdAt} />
              </span>
            </>
          )
        }
        acts={
          <>
            {b && isActive(b.status) && !b.cancelRequested && (
              <Gated allowed={approver} needs={access.needs("deploy.approve")}>
                <Btn
                  icon={<IconPlayerStop {...ico} />}
                  disabled={!approver}
                  onClick={() => setConfirmStop(true)}
                >
                  Stop
                </Btn>
              </Gated>
            )}
            <Gated allowed={canBuild} needs={access.needs("deploy.trigger")}>
              <Btn disabled={!canBuild} loading={again.isPending} onClick={() => again.mutate(id)}>
                {requestLabel(approver, "Build again", "Request build")}
              </Btn>
            </Gated>
          </>
        }
      />
      <RequestedNotice slug={slug} data={again.data} />
      {b?.commitMessage && <p className="ap-sm rise ap-i1">{b.commitMessage.split("\n")[0]}</p>}
      {b?.status === "cancelled" ? (
        <ApBan tone="warn">
          <b className="font-medium">Build stopped.</b> The version that is live was not changed.
        </ApBan>
      ) : (
        b?.error && (
          <ApBan tone="bad">
            <b className="font-medium">Build failed.</b> {b.error}
          </ApBan>
        )
      )}
      <div className="rise ap-i1">
        <LogPane
          label="Build log"
          lines={log.lines}
          ended={log.ended}
          failed={log.failed}
          markIf={TRUNCATED}
          endText={(e) =>
            `Build finished: ${e.status.replace("_", " ")}${e.error ? `. ${e.error}` : ""}`
          }
          onDownload={(shown) =>
            saveText(`${app}-build-${shortSha(b?.commitSha ?? null)}.txt`, downloadLines(shown))
          }
        />
        {log.failed && (
          <ApBan tone="bad">The log stream couldn't be opened. Reload the page to try again.</ApBan>
        )}
      </div>
      <StopBuildDialog
        target={confirmStop ? { id, sha: b?.commitSha ?? null } : null}
        onClose={() => setConfirmStop(false)}
        stop={stop}
      />
    </>
  );
}
