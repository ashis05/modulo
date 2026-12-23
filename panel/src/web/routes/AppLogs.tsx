import { useQuery } from "@tanstack/react-query";
import { ApBlockSkeleton } from "../components/ApUi";
import { shortSha } from "../components/Build";
import { DeploymentStatus } from "../components/Deployment";
import { LogsPanel } from "../components/obs/LogsPanel";
import { ErrorBanner, PageHeader } from "../components/ui";
import { useProjectAccess } from "../lib/access";
import { windowFromSearch } from "../lib/obs";
import { appQuery } from "../lib/queries";
import { useTitle } from "../lib/title";

// An app's runtime logs, Live and History. `from` and `to` (a window
// from a crash row) open History at that window; the search text is never in the URL.
export function AppLogs({
  slug,
  app,
  from,
  to,
}: {
  slug: string;
  app: string;
  from?: string;
  to?: string;
}) {
  useTitle(`Logs · ${app}`);
  const access = useProjectAccess(slug);
  const detail = useQuery(appQuery(slug, app));

  if (detail.error) return <ErrorBanner error={detail.error} retry={() => void detail.refetch()} />;

  const cur = detail.data?.currentDeployment;
  return (
    <>
      <PageHeader
        label="stdout / stderr"
        title="Runtime logs"
        sub={
          cur ? (
            <>
              <DeploymentStatus status={cur.status} />
              <span className="ap-sm">
                container {app}-{shortSha(cur.commitSha)}
              </span>
            </>
          ) : (
            <span className="ap-mono ap-mute">{app}</span>
          )
        }
      />
      <div className="rise ap-i1">
        {access.loading || detail.isPending ? (
          <ApBlockSkeleton />
        ) : (
          <LogsPanel
            target={{ kind: "app", slug, name: app }}
            allowed={access.can("logs.view")}
            needs={access.needs("logs.view")}
            running={!!detail.data?.currentDeployment}
            initialWindow={windowFromSearch(from, to)}
          />
        )}
      </div>
    </>
  );
}
