import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { useEffect, useState } from "react";
import { type ChangeData, ChangeDetailView } from "../components/ChangeDetail";
import { useToast } from "../components/Toast";
import { Backlink, ErrorBanner, PageHeader, Skeleton } from "../components/ui";
import { useProjectAccess } from "../lib/access";
import { api, unwrap } from "../lib/api";
import {
  approveOutcome,
  type PlanItem,
  type RemovalChoice,
  type RemovalChoices,
  removalsBody,
  requestTitle,
} from "../lib/changes";
import { errorMessage } from "../lib/errors";
import { changeQuery } from "../lib/queries";
import { useTitle } from "../lib/title";

export function ApprovalDetail({ slug, id }: { slug: string; id: string }) {
  const access = useProjectAccess(slug);
  const qc = useQueryClient();
  const toast = useToast();
  const q = useQuery(changeQuery(slug, id));
  const latest = q.data?.change as ChangeData | undefined;
  useTitle(latest ? requestTitle(latest) : "Request");

  // The plan the reader is looking at. A refetch that brings a different plan does not replace
  // it by itself: approving sends the hash of what is on screen, so what is on screen must be
  // what was read.
  const [shown, setShown] = useState<ChangeData | null>(null);
  const [choices, setChoices] = useState<RemovalChoices>({});
  const [notice, setNotice] = useState<string | null>(null);
  const [errorText, setErrorText] = useState<string | null>(null);

  useEffect(() => {
    if (latest && !shown) setShown(latest);
  }, [latest, shown]);

  const stale = !!latest && !!shown && latest.planHash !== shown.planHash;
  // Status and decision always follow the server; the plan follows the reader.
  const view: ChangeData | null =
    shown && latest ? { ...latest, plan: shown.plan, planHash: shown.planHash } : null;

  const refresh = async () => {
    await qc.invalidateQueries({ queryKey: ["project", slug, "changes"] });
  };
  const showNew = () => {
    if (latest) setShown(latest);
    setChoices({});
  };

  const approve = useMutation({
    mutationFn: (confirmName?: string) => {
      const v = shown as ChangeData;
      return unwrap(
        api.projects[":slug"].changes[":id"].approve.$post({
          param: { slug, id },
          json: {
            planHash: v.planHash,
            removals: removalsBody(v.plan as PlanItem[], choices),
            ...(confirmName !== undefined ? { confirmName } : {}),
          },
        }),
      );
    },
    onMutate: () => {
      setNotice(null);
      setErrorText(null);
    },
    onSuccess: async () => {
      toast("Approved. Applying now");
      await refresh();
    },
    onError: async (err) => {
      const o = approveOutcome(err);
      if (o.kind === "reload") {
        // Read the request again and say what happened. Approving again is the person's call.
        setNotice(o.message);
        setChoices({});
        const fresh = await q.refetch();
        if (fresh.data) setShown(fresh.data.change as ChangeData);
        await qc.invalidateQueries({ queryKey: ["project", slug, "changes"] });
      } else {
        setErrorText(o.message || errorMessage(err));
      }
    },
  });

  const reject = useMutation({
    mutationFn: () =>
      unwrap(api.projects[":slug"].changes[":id"].reject.$post({ param: { slug, id } })),
    onMutate: () => {
      setNotice(null);
      setErrorText(null);
    },
    onSuccess: async () => {
      toast("Request rejected");
      await refresh();
    },
    onError: async (err) => {
      const o = approveOutcome(err);
      if (o.kind === "reload") {
        setNotice(o.message);
        await refresh();
      } else {
        setErrorText(errorMessage(err));
      }
    },
  });

  if (q.error) return <ErrorBanner error={q.error} retry={() => void q.refetch()} />;

  return (
    <>
      <Backlink to={`/projects/${encodeURIComponent(slug)}/approvals`}>Approvals</Backlink>
      <PageHeader label="request" title={view ? requestTitle(view) : "Request"} />
      {!view ? (
        <div aria-busy="true">
          <Skeleton w="100%" h={120} />
        </div>
      ) : (
        <ChangeDetailView
          change={view}
          mayApprove={access.can("deploy.approve")}
          choices={choices}
          onChoice={(app: string, c: RemovalChoice | undefined) =>
            setChoices((s) => ({ ...s, [app]: c }))
          }
          onApprove={(name) => approve.mutate(name)}
          onReject={() => reject.mutate()}
          approving={approve.isPending}
          rejecting={reject.isPending}
          notice={notice}
          stale={stale}
          onShowNew={showNew}
          errorText={errorText}
        />
      )}
    </>
  );
}
