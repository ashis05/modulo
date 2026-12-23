import { IconCopy, IconExternalLink, IconHammer, IconRocket } from "@tabler/icons-react";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { Link, useNavigate } from "@tanstack/react-router";
import { AppStorageView } from "../components/AppStorage";
import { ApBan, ApEmpty, ApTable, ApTableSkeleton } from "../components/ApUi";
import { BuildStatus, duration, modeLabel, shortSha } from "../components/Build";
import { DeploymentStatus, triggerLabel, useRedeploy } from "../components/Deployment";
import { Gated } from "../components/Gated";
import { CrashCard } from "../components/obs/CrashList";
import { MetricStats } from "../components/obs/MetricStats";
import { RequestedNotice } from "../components/Requested";
import { useToast } from "../components/Toast";
import { Btn, ErrorBanner, ico, PageHeader, Time } from "../components/ui";
import { useProjectAccess } from "../lib/access";
import { api, unwrap } from "../lib/api";
import { requestLabel } from "../lib/changes";
import { errorMessage } from "../lib/errors";
import { useAppHost } from "../lib/instance";
import { appQuery, buildsQuery, cratesQuery } from "../lib/queries";
import { useTitle } from "../lib/title";

// "Build again" queues a build; it never deploys.
export function useBuildAgain(slug: string, app: string) {
  const qc = useQueryClient();
  const toast = useToast();
  const navigate = useNavigate();
  return useMutation({
    mutationFn: (fromBuildId?: string) =>
      unwrap(
        api.projects[":slug"].apps[":app"].builds.$post({
          param: { slug, app },
          json: fromBuildId ? { fromBuildId } : {},
        }),
      ),
    onSuccess: async (b) => {
      if ("requested" in b) {
        await qc.invalidateQueries({ queryKey: ["project", slug, "changes"] });
        toast("Waiting for approval");
        return;
      }
      await qc.invalidateQueries({ queryKey: ["project", slug, "apps"] });
      toast("Build queued");
      await navigate({
        to: "/projects/$slug/apps/$app/builds/$id",
        params: { slug, app, id: b.id },
      });
    },
  });
}

const COLS = [
  "Status",
  { h: "Commit", cls: "grow" },
  { h: "Mode", cls: "hide-m" },
  { h: "Duration", cls: "hide-m" },
  "When",
  { h: "", cls: "r" },
];

export function AppDetail({ slug, app }: { slug: string; app: string }) {
  const appHost = useAppHost();
  const access = useProjectAccess(slug);
  const detail = useQuery(appQuery(slug, app));
  const list = useQuery(buildsQuery(slug, app));
  const again = useBuildAgain(slug, app);
  const redeploy = useRedeploy(slug, app);
  const toast = useToast();
  useTitle(detail.data?.name ?? app);

  const canBuild = access.can("deploy.trigger");
  // Developers can't approve: their build and redeploy only file a request.
  const approver = access.can("deploy.approve");
  const buildLabel = requestLabel(approver, "Build again", "Request build");
  const redeployLabel = requestLabel(approver, "Redeploy", "Request redeploy");
  const canMetrics = access.can("metrics.view");
  const crates = useQuery({ ...cratesQuery(slug), enabled: access.can("crate.view") });

  if (detail.error) return <ErrorBanner error={detail.error} retry={() => void detail.refetch()} />;
  const a = detail.data;
  const cur = a?.currentDeployment;
  const latest = list.data?.builds[0];

  const acts = (
    <>
      {a?.liveUrl && (
        <a className="btn" href={a.liveUrl} target="_blank" rel="noreferrer">
          <IconExternalLink {...ico} />
          Open
        </a>
      )}
      <Gated allowed={canBuild} needs={access.needs("deploy.trigger")}>
        <Btn
          icon={<IconHammer {...ico} />}
          disabled={!canBuild}
          loading={again.isPending}
          onClick={() => again.mutate(undefined)}
        >
          {buildLabel}
        </Btn>
      </Gated>
      <Gated allowed={canBuild} needs={access.needs("deploy.trigger")}>
        <Btn
          kind="primary"
          icon={<IconRocket {...ico} />}
          disabled={!canBuild || !a?.liveUrl || a.status !== "active"}
          loading={redeploy.isPending}
          onClick={() => redeploy.mutate()}
        >
          {redeployLabel}
        </Btn>
      </Gated>
    </>
  );

  return (
    <>
      <PageHeader
        label="app"
        title={a?.name ?? app}
        sub={
          <>
            {a && <DeploymentStatus status={cur?.status} />}
            {a?.liveUrl ? (
              <span className="inline-flex items-center gap-2">
                <a className="ap-mono ap-link" href={a.liveUrl} target="_blank" rel="noreferrer">
                  {a.liveUrl.replace("https://", "")}
                </a>
                <Btn
                  size="sm"
                  kind="ghost"
                  icon={<IconCopy {...ico} />}
                  aria-label="Copy the live URL"
                  onClick={() => {
                    void navigator.clipboard?.writeText(a.liveUrl as string);
                    toast("URL copied");
                  }}
                />
              </span>
            ) : (
              <span className="ap-mono ap-mute">{appHost(app)}</span>
            )}
            {a && (
              <span className="ap-sm">
                {a.repoFullName}@{a.productionBranch}
              </span>
            )}
          </>
        }
        acts={acts}
      />
      {a?.status === "deleting" && <ApBan tone="warn">Deleting this app…</ApBan>}
      {a?.needsRedeploy && (
        <ApBan
          tone="warn"
          acts={
            <Gated allowed={canBuild} needs={access.needs("deploy.trigger")}>
              <Btn
                size="sm"
                icon={<IconRocket {...ico} />}
                disabled={!canBuild}
                loading={redeploy.isPending}
                onClick={() => redeploy.mutate()}
              >
                {redeployLabel}
              </Btn>
            </Gated>
          }
        >
          <b className="font-medium">Env vars changed since the last deploy.</b>{" "}
          <span className="ap-sm">Redeploy to apply them to the running container.</span>
        </ApBan>
      )}
      <RequestedNotice slug={slug} data={redeploy.data ?? again.data} />
      {(again.error || redeploy.error) && (
        <p className="ap-err" role="alert">
          {errorMessage(again.error ?? redeploy.error)}
        </p>
      )}
      <div className="ap-card rise ap-i1">
        <div className="top">
          <div className="ap-label">current deployment</div>
          {cur && (
            <span className="ap-sm">
              {triggerLabel(cur.trigger)} · <Time iso={cur.liveAt ?? cur.createdAt} />
            </span>
          )}
        </div>
        {cur ? (
          <div className="ap-dep">
            <Link
              to="/projects/$slug/apps/$app/deployments/$id"
              params={{ slug, app, id: cur.id }}
              className="sha"
            >
              {shortSha(cur.commitSha)}
            </Link>
            <span className="msg">{cur.commitMessage?.split("\n")[0]}</span>
          </div>
        ) : (
          <p className="ap-mute ap-dep">
            No deployment yet. Push to{" "}
            <span className="ap-mono">{a?.productionBranch ?? "the production branch"}</span>.
          </p>
        )}
        {latest && (
          <div className="ap-dep-foot">
            <span className="ap-label">latest build</span>
            <BuildStatus status={latest.status} />
            <Link
              to="/projects/$slug/apps/$app/builds/$id"
              params={{ slug, app, id: latest.id }}
              className="ap-mono ap-link"
            >
              {shortSha(latest.commitSha)}
            </Link>
          </div>
        )}
      </div>
      {canMetrics && cur && (
        <div className="rise ap-i2 ap-after-card">
          <MetricStats
            target={{ kind: "app", slug, name: app }}
            wrap={(card) => (
              <Link
                to="/projects/$slug/apps/$app/metrics"
                params={{ slug, app }}
                className="obs-statlink"
              >
                {card}
              </Link>
            )}
          />
        </div>
      )}
      {a && (
        <div className="ap-grid two rise ap-i2">
          <div className="ap-card">
            <div className="ap-label">source</div>
            <dl className="ap-kv">
              <dt>repository</dt>
              <dd className="ap-mono">{a.repoFullName}</dd>
              <dt>branch</dt>
              <dd className="ap-mono">{a.productionBranch}</dd>
              <dt>root</dt>
              <dd className="ap-mono">{a.rootDir}</dd>
            </dl>
          </div>
          <div className="ap-card">
            <div className="ap-label">runtime</div>
            <dl className="ap-kv">
              <dt>user</dt>
              <dd className="ap-mono">non-root</dd>
              <dt>caps</dt>
              <dd className="ap-mono">drop ALL · no-new-privileges</dd>
              <dt>limits</dt>
              <dd className="ap-mono">
                {a.cpuMillis / 1000} cpu · {a.memoryMb} MB
              </dd>
              <dt>network</dt>
              <dd className="ap-mono">
                own project network <span className="ap-sm">· no published ports</span>
              </dd>
            </dl>
          </div>
        </div>
      )}
      {a && crates.data && (
        <div className="rise ap-i2 ap-after-card">
          <AppStorageView slug={slug} app={app} data={crates.data} />
        </div>
      )}
      {canMetrics && (
        <div className="rise ap-i2 ap-after-card">
          <CrashCard
            target={{ kind: "app", slug, name: app }}
            link={(c) => (
              <Link to="/projects/$slug/apps/$app/metrics" params={{ slug, app }}>
                {c}
              </Link>
            )}
          />
        </div>
      )}
      <div className="rise ap-i2">
        <h2 className="ap-h3">builds</h2>
        {list.error ? (
          <ErrorBanner error={list.error} retry={() => void list.refetch()} />
        ) : list.isPending ? (
          <ApTableSkeleton cols={COLS} />
        ) : list.data.builds.length === 0 ? (
          <ApEmpty title="No builds yet">
            The next push to{" "}
            <span className="ap-mono">{a?.productionBranch ?? "the production branch"}</span> starts
            one, or use "Build again".
          </ApEmpty>
        ) : (
          <ApTable cols={COLS} label="Builds">
            {list.data.builds.map((b) => (
              <tr key={b.id} className="row-go">
                <td>
                  <BuildStatus status={b.status} />
                </td>
                <td className="trunc">
                  <Link
                    to="/projects/$slug/apps/$app/builds/$id"
                    params={{ slug, app, id: b.id }}
                    className="sha row-link"
                    aria-label={`Build logs for ${shortSha(b.commitSha)}`}
                  >
                    {shortSha(b.commitSha)}
                  </Link>{" "}
                  <span className="ap-mute">{b.commitMessage?.split("\n")[0]}</span>
                </td>
                <td className="hide-m">
                  {b.mode && <span className="ap-chip">{modeLabel(b.mode)}</span>}
                </td>
                <td className="hide-m sm ap-num">{duration(b.startedAt, b.finishedAt)}</td>
                <td className="sm">
                  <Time iso={b.createdAt} />
                </td>
                <td className="r">
                  <Gated allowed={canBuild} needs={access.needs("deploy.trigger")}>
                    <Btn
                      size="sm"
                      disabled={!canBuild}
                      loading={again.isPending && again.variables === b.id}
                      onClick={() => again.mutate(b.id)}
                    >
                      {buildLabel}
                    </Btn>
                  </Gated>
                </td>
              </tr>
            ))}
          </ApTable>
        )}
      </div>
    </>
  );
}
