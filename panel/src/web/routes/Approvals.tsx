import { IconChecklist } from "@tabler/icons-react";
import { useQuery } from "@tanstack/react-query";
import { Link } from "@tanstack/react-router";
import { ApEmpty, ApTable, ApTableSkeleton } from "../components/ApUi";
import { ChangeStatus, Who } from "../components/Changes";
import { ErrorBanner, ico, PageHeader, Time } from "../components/ui";
import { useProjectAccess } from "../lib/access";
import { commitTitle, type PlanItem, planSummary, requestTitle } from "../lib/changes";
import { changesQuery } from "../lib/queries";
import { useTitle } from "../lib/title";

const COLS = [{ h: "Request", cls: "grow" }, { h: "From", cls: "hide-m" }, "Status", "When"];

export function Approvals({ slug }: { slug: string }) {
  useTitle("Approvals");
  const access = useProjectAccess(slug);
  const list = useQuery(changesQuery(slug));
  const approver = access.can("deploy.approve");
  const waiting = list.data?.changes.filter((c) => c.status === "pending").length;

  return (
    <>
      <PageHeader
        label={waiting === undefined ? "approvals" : `${waiting} waiting`}
        title="Approvals"
        sub={
          approver ? (
            <span>
              Pushes and deploys from members wait here until you approve them. Your own pushes
              apply straight away.
            </span>
          ) : (
            <span>
              Your pushes and deploys wait here until a project admin approves them. You can see
              their status, not decide.
            </span>
          )
        }
      />
      <div className="rise ap-i1">
        {list.error ? (
          <ErrorBanner error={list.error} retry={() => void list.refetch()} />
        ) : list.isPending ? (
          <ApTableSkeleton cols={COLS} />
        ) : list.data.changes.length === 0 ? (
          <ApEmpty title="Nothing to approve">
            A member's push, build, redeploy or rollback shows up here before it runs.
          </ApEmpty>
        ) : (
          <ApTable cols={COLS} label="Requests">
            {list.data.changes.map((c) => (
              <tr key={c.id} className="row-go">
                <td className="trunc">
                  <Link
                    to="/projects/$slug/approvals/$id"
                    params={{ slug, id: c.id }}
                    className="row-link chg-row-link"
                  >
                    {requestTitle(c)}
                  </Link>
                  <div className="ap-sm">
                    {c.commitSha && <span className="ap-mono">{c.commitSha.slice(0, 7)} </span>}
                    {commitTitle(c.commitMessage, 90)}
                    {c.kind === "push" && planSummary(c.plan as PlanItem[]) && (
                      <span> · {planSummary(c.plan as PlanItem[])}</span>
                    )}
                  </div>
                </td>
                <td className="hide-m sm">
                  <Who change={c} />
                </td>
                <td>
                  <ChangeStatus status={c.status} />
                </td>
                <td className="sm">
                  <Time iso={c.createdAt} />
                </td>
              </tr>
            ))}
          </ApTable>
        )}
      </div>
      {list.data && list.data.changes.length > 0 && (
        <p className="ap-sm ap-after-card">
          <IconChecklist {...ico} /> The newest 50 requests.
        </p>
      )}
    </>
  );
}
