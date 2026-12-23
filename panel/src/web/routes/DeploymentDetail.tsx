import { useQuery, useQueryClient } from "@tanstack/react-query";
import { Link } from "@tanstack/react-router";
import { useState } from "react";
import { ApBan } from "../components/ApUi";
import { downloadLines, LogPane, shortSha, spanLabel, useLogStream } from "../components/Build";
import { DeploymentStatus, errorHint, triggerLabel } from "../components/Deployment";
import { saveText } from "../components/obs/saveText";
import { ErrorBanner, PageHeader, Time } from "../components/ui";
import { deploymentQuery } from "../lib/queries";
import { useTitle } from "../lib/title";

// The release command's output sits between these two markers (agent/internal/deploy/release.go).
// It folds into a group that can be collapsed; everything else stays a plain line.
export const RELEASE_FOLD = {
  start: /^==> Running the release command\b/,
  end: /^==> The release command (finished|failed|was interrupted|did not finish|could not be started)\b/,
} as const;

export function DeploymentDetail({ slug, app, id }: { slug: string; app: string; id: string }) {
  const dep = useQuery(deploymentQuery(slug, app, id));
  const qc = useQueryClient();
  const d = dep.data;
  useTitle(d ? `Deployment ${shortSha(d.commitSha)}` : "Deployment");

  const [onEnd] = useState(() => () => {
    void qc.invalidateQueries({ queryKey: ["project", slug, "apps", app] });
  });
  const log = useLogStream(`/api/projects/${slug}/apps/${app}/deployments/${id}/logs`, onEnd);

  if (dep.error) return <ErrorBanner error={dep.error} retry={() => void dep.refetch()} />;

  const hint = d ? errorHint(d.error) : null;
  return (
    <>
      <PageHeader
        label="deployment"
        title={`Deployment ${shortSha(d?.commitSha ?? null)}`}
        sub={
          d && (
            <>
              <DeploymentStatus status={d.status} />
              <span className="ap-sm">{d.commitMessage?.split("\n")[0]}</span>
            </>
          )
        }
      />
      {d && (
        <div className="ap-card rise ap-i1">
          <dl className="ap-kv ap-kv-flush">
            <dt>Commit</dt>
            <dd>
              <span className="ap-mono">{shortSha(d.commitSha)}</span>{" "}
              <span className="ap-mute">{d.commitMessage?.split("\n")[0]}</span>
            </dd>
            <dt>Trigger</dt>
            <dd>
              {triggerLabel(d.trigger)}
              {d.requestedByLogin && <span className="ap-mute"> · {d.requestedByLogin}</span>}
            </dd>
            <dt>Started</dt>
            <dd>
              <Time iso={d.startedAt ?? d.createdAt} />
              {d.startedAt && (
                <span className="ap-mute">
                  {" "}
                  · {spanLabel(d.startedAt, d.liveAt ?? d.finishedAt)}
                </span>
              )}
            </dd>
            <dt>Build</dt>
            <dd>
              <Link
                to="/projects/$slug/apps/$app/builds/$id"
                params={{ slug, app, id: d.buildId }}
                className="ap-link"
              >
                Build log
              </Link>
            </dd>
          </dl>
        </div>
      )}
      {d?.error && (
        <ApBan tone="bad" className="ap-after-card">
          {d.error}
          {hint && (
            <>
              <br />
              {hint}
            </>
          )}
        </ApBan>
      )}
      <div className="rise ap-i2 ap-after-card">
        <LogPane
          label="Deploy log"
          lines={log.lines}
          ended={log.ended}
          failed={log.failed}
          fold={RELEASE_FOLD}
          endText={(e) => `Deployment finished: ${e.status}`}
          onDownload={(shown) =>
            saveText(`${app}-deploy-${shortSha(d?.commitSha ?? null)}.txt`, downloadLines(shown))
          }
        />
        {log.failed && (
          <ApBan tone="bad">The log stream couldn't be opened. Reload the page to try again.</ApBan>
        )}
      </div>
    </>
  );
}
