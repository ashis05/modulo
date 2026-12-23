import { IconHistory } from "@tabler/icons-react";
import { useQuery } from "@tanstack/react-query";
import { Link } from "@tanstack/react-router";
import { ApEmpty, ApTable, ApTableSkeleton } from "../components/ApUi";
import { duration, shortSha } from "../components/Build";
import { ErrorBanner, PageHeader, Time } from "../components/ui";
import { kindLabel, projectMigrationsQuery, runErrorText } from "../lib/releases";
import { useTitle } from "../lib/title";
import { RunStatus } from "./AppMigrations";

// Every app's latest release run and any undo or restore running now, with a link
// into the app's Migrations tab. It holds runs and statuses only, so every member can open it.

const COLS = [
  "App",
  "Latest run",
  "Status",
  { h: "Commit", cls: "hide-narrow" },
  { h: "Took", cls: "hide-narrow" },
  "When",
  { h: "Now", cls: "grow" },
];

export function ProjectMigrations({ slug }: { slug: string }) {
  useTitle("Migrations");
  const q = useQuery(projectMigrationsQuery(slug));
  return (
    <>
      <PageHeader
        label="migrations"
        title="Migrations"
        sub={
          <span>
            The latest release run of every app. Open an app's tab to see its history, snapshots and
            rollback actions.
          </span>
        }
      />
      <div className="rise ap-i1">
        {q.error ? (
          <ErrorBanner error={q.error} retry={() => void q.refetch()} />
        ) : q.isPending ? (
          <ApTableSkeleton cols={COLS} />
        ) : q.data.apps.length === 0 ? (
          <ApEmpty title="No apps yet">Add an app, then set its release command.</ApEmpty>
        ) : (
          <ApTable cols={COLS} label="Latest release runs">
            {q.data.apps.map((a) => {
              const r = a.latestRun;
              const err = runErrorText(r?.errorCode);
              return (
                <tr key={a.slug}>
                  <td>
                    <Link
                      to="/projects/$slug/apps/$app/migrations"
                      params={{ slug, app: a.slug }}
                      className="row-link"
                    >
                      {a.slug}
                    </Link>
                  </td>
                  <td className="sm">
                    {r ? kindLabel(r.kind) : <span className="ap-mute">No runs</span>}
                    {!r && !a.hasReleaseCommand && (
                      <span className="ap-mute"> · no release command</span>
                    )}
                  </td>
                  <td>
                    {r ? (
                      <>
                        <RunStatus status={r.status} />
                        {err && <div className="ap-sm ap-mute">{err}</div>}
                      </>
                    ) : (
                      <span className="ap-mute">—</span>
                    )}
                  </td>
                  <td className="sm hide-narrow">
                    {r?.deploymentId ? (
                      <Link
                        to="/projects/$slug/apps/$app/deployments/$id"
                        params={{ slug, app: a.slug, id: r.deploymentId }}
                        className="sha"
                      >
                        {shortSha(r.commitSha)}
                      </Link>
                    ) : (
                      "—"
                    )}
                  </td>
                  <td className="sm ap-num hide-narrow">
                    {r?.startedAt && r.finishedAt ? duration(r.startedAt, r.finishedAt) : "—"}
                  </td>
                  <td className="sm">{r ? <Time iso={r.createdAt} /> : "—"}</td>
                  <td className="sm">
                    {a.action ? (
                      <Link
                        to="/projects/$slug/apps/$app/migrations"
                        params={{ slug, app: a.slug }}
                        className="link-inline"
                      >
                        <IconHistory className="ico" stroke={1.75} /> {kindLabel(a.action.kind)}{" "}
                        {a.action.status === "queued" ? "waiting" : "running"}
                      </Link>
                    ) : (
                      <span className="ap-mute">Idle</span>
                    )}
                  </td>
                </tr>
              );
            })}
          </ApTable>
        )}
      </div>
    </>
  );
}
