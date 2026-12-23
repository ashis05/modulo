import { IconLock } from "@tabler/icons-react";
import { useQuery } from "@tanstack/react-query";
import { Link, useNavigate } from "@tanstack/react-router";
import { ApBlockSkeleton } from "../components/ApUi";
import type { CrashLinks } from "../components/obs/CrashList";
import { MetricsPanel } from "../components/obs/MetricsPanel";
import { Empty, ErrorBanner, ico, PageHeader } from "../components/ui";
import { useProjectAccess } from "../lib/access";
import { appQuery, deploymentsQuery } from "../lib/queries";
import { useTitle } from "../lib/title";

// An app's CPU, memory and network, with deployment and crash markers,
// and its crash list.
export function AppMetrics({ slug, app }: { slug: string; app: string }) {
  useTitle(`Metrics · ${app}`);
  const access = useProjectAccess(slug);
  const detail = useQuery(appQuery(slug, app));
  const canMetrics = access.can("metrics.view");
  const deployments = useQuery({ ...deploymentsQuery(slug, app), enabled: canMetrics });
  const navigate = useNavigate();

  const links: CrashLinks = {
    logs: (w, children) => (
      <Link
        to="/projects/$slug/apps/$app/logs"
        params={{ slug, app }}
        search={{ from: w.from, to: w.to }}
        className="btn sm ghost"
      >
        {children}
      </Link>
    ),
    deployment: (id, children) => (
      <Link to="/projects/$slug/apps/$app/deployments/$id" params={{ slug, app, id }}>
        {children}
      </Link>
    ),
  };

  if (detail.error) return <ErrorBanner error={detail.error} retry={() => void detail.refetch()} />;

  return (
    <>
      <PageHeader
        label="container stats"
        title="Metrics"
        sub={<span>CPU, memory and network of the running container.</span>}
      />
      <div className="rise ap-i1">
        {access.loading || detail.isPending ? (
          <ApBlockSkeleton />
        ) : !canMetrics ? (
          <Empty icon={<IconLock {...ico} className="ico lg" />} title="Metrics need a higher role">
            Ask a project admin for access.
          </Empty>
        ) : (
          <MetricsPanel
            target={{ kind: "app", slug, name: app }}
            running={!!detail.data?.currentDeployment}
            canLines={access.can("logs.view")}
            links={links}
            deploymentIds={deployments.data?.deployments.map((d) => d.id)}
            onOpenDeployment={(id) =>
              void navigate({
                to: "/projects/$slug/apps/$app/deployments/$id",
                params: { slug, app, id },
              })
            }
          />
        )}
      </div>
    </>
  );
}
