import {
  IconArchive,
  IconArrowUpRight,
  IconChecklist,
  IconPlus,
  IconRocket,
} from "@tabler/icons-react";
import { useQuery } from "@tanstack/react-query";
import { Link } from "@tanstack/react-router";
import { BuildStatus } from "../components/Build";
import { ConnectedRepos } from "../components/ConnectRepo";
import { DbPill, fmtMb } from "../components/DatabaseCard";
import { Gated } from "../components/Gated";
import { Banner, Btn, Empty, ErrorBanner, ico, PageHeader, Skeleton, Time } from "../components/ui";
import { useProjectAccess } from "../lib/access";
import { useAppHost } from "../lib/instance";
import { appsQuery, changesQuery, databasesQuery } from "../lib/queries";
import { useTitle } from "../lib/title";

const ARTICLE: Record<string, string> = {
  owner: "the owner",
  admin: "an admin",
  developer: "a developer",
  viewer: "a viewer",
};

export function ProjectOverview({ slug }: { slug: string }) {
  const host = useAppHost();
  const { project, role, can, needs } = useProjectAccess(slug);
  useTitle(project?.name ?? "Project");
  const canManage = can("app.manage");
  const apps = useQuery(appsQuery(slug));
  const dbs = useQuery(databasesQuery(slug));
  const waiting = useQuery(changesQuery(slug, "pending")).data?.changes.length ?? 0;
  const canConnect = can("app.manage") && can("deploy.approve");

  const newApp = (
    <Gated allowed={canManage} needs={needs("app.manage")}>
      {canManage ? (
        <Link to="/projects/$slug/apps/new" params={{ slug }} className="btn primary">
          <IconPlus {...ico} />
          New app
        </Link>
      ) : (
        <Btn kind="primary" icon={<IconPlus {...ico} />} disabled>
          New app
        </Btn>
      )}
    </Gated>
  );

  return (
    <div className="pg">
      <PageHeader
        label="project"
        title={project?.name ?? slug}
        sub={role ? `You're ${ARTICLE[role]}` : "Platform admin view"}
        acts={
          <>
            <Link to="/projects/$slug/backups" params={{ slug }} className="btn">
              <IconArchive {...ico} />
              Backups
            </Link>
            {newApp}
          </>
        }
      />
      {waiting > 0 && (
        <Banner
          tone="run"
          icon={<IconChecklist {...ico} />}
          acts={
            <Link to="/projects/$slug/approvals" params={{ slug }} className="btn sm">
              {can("deploy.approve") ? "Review" : "See requests"}
            </Link>
          }
        >
          <b>
            {waiting} {waiting === 1 ? "request is" : "requests are"} waiting for approval.
          </b>{" "}
          {can("deploy.approve")
            ? "Nothing in them runs until you approve."
            : "Nothing in them runs until a project admin approves."}
        </Banner>
      )}
      <div className="pg-sec first">
        <span className="label">01 / 03 · apps</span>
      </div>
      {apps.error ? (
        <ErrorBanner error={apps.error} retry={() => void apps.refetch()} />
      ) : apps.isPending ? (
        <div className="pj-grid" aria-busy="true">
          {[0, 1, 2].map((i) => (
            <div key={i} className="pj-card">
              <Skeleton w="45%" />
              <Skeleton w="60%" h={11} mt={10} />
              <Skeleton w="80%" h={11} mt={22} />
            </div>
          ))}
        </div>
      ) : apps.data.apps.length === 0 ? (
        <Empty
          icon={<IconRocket {...ico} className="ico lg" />}
          title="No apps yet"
          action={
            canManage ? (
              <Link to="/projects/$slug/apps/new" params={{ slug }} className="btn primary">
                Connect a repository
              </Link>
            ) : (
              <p className="faint sm" style={{ margin: 0 }}>
                Ask a project admin to add one.
              </p>
            )
          }
        >
          Connect a GitHub repo and modulo builds it and runs it at{" "}
          <span className="mono">{host("<app>")}</span>.
        </Empty>
      ) : (
        <div className="pj-grid">
          {apps.data.apps.map((a, i) => (
            <Link
              key={a.id}
              to="/projects/$slug/apps/$app"
              params={{ slug, app: a.slug }}
              className="pj-card rise"
              style={{ "--i": i + 1 } as React.CSSProperties}
            >
              <div className="pj-top">
                <div>
                  <div className="pj-nm">{a.name}</div>
                  <div className="pj-meta">{host(a.slug)}</div>
                </div>
                <BuildStatus status={a.latestBuild?.status} />
              </div>
              <dl className="pg-kv">
                <dt>last deploy</dt>
                <dd>
                  <Time iso={a.latestBuild?.createdAt ?? a.updatedAt} />
                  {a.latestBuild?.commitSha && (
                    <span className="pg-sm"> · {a.latestBuild.commitSha.slice(0, 7)}</span>
                  )}
                </dd>
                {a.latestBuild?.commitMessage && (
                  <>
                    <dt>commit</dt>
                    <dd className="pg-commit">{a.latestBuild.commitMessage}</dd>
                  </>
                )}
              </dl>
              <div className="pj-foot">
                <span>{a.repoFullName}</span>
                <IconArrowUpRight {...ico} />
              </div>
            </Link>
          ))}
          {canManage && (
            <Link
              to="/projects/$slug/apps/new"
              params={{ slug }}
              className="pj-card pj-add rise"
              style={{ "--i": apps.data.apps.length + 1 } as React.CSSProperties}
            >
              <span>
                <IconPlus {...ico} /> Add app
              </span>
            </Link>
          )}
        </div>
      )}
      <div className="pg-sec">
        <span className="label">02 / 03 · databases</span>
        <Link to="/projects/$slug/databases" params={{ slug }} className="link-inline sm">
          {dbs.data?.databases.length === 0 ? "Add one" : "Manage"}
        </Link>
      </div>
      {dbs.data && (
        <div className="pj-grid">
          {dbs.data.databases.length === 0 ? (
            <div className="pg-empty">No databases in this project yet.</div>
          ) : (
            dbs.data.databases.map((d, i) => {
              const body = (
                <>
                  <div className="pj-top">
                    <div>
                      <div className="pj-nm">{d.name}</div>
                      <div className="pj-meta">
                        {d.kind} {d.version} · internal only
                      </div>
                    </div>
                    <DbPill status={d.status} />
                  </div>
                  <div className="pj-foot">
                    <span>{fmtMb(d.memoryMb)} memory limit</span>
                    {d.status === "ready" && <IconArrowUpRight {...ico} />}
                  </div>
                </>
              );
              const style = { "--i": i + 1 } as React.CSSProperties;
              return d.status === "ready" ? (
                <Link
                  key={d.id}
                  to="/projects/$slug/databases/$db"
                  params={{ slug, db: d.name }}
                  className="pj-card rise"
                  style={style}
                >
                  {body}
                </Link>
              ) : (
                <div key={d.id} className="pj-card rise" style={style}>
                  {body}
                </div>
              );
            })
          )}
        </div>
      )}
      <ConnectedRepos slug={slug} canConnect={canConnect} needs={needs("deploy.approve")} />
    </div>
  );
}
