import { IconCheck, IconX } from "@tabler/icons-react";
import { useState } from "react";
import {
  canApprove,
  clip,
  commitTitle,
  type Freshness,
  isReleaseKind,
  kindSentence,
  outOfDateText,
  type PlanItem,
  type RemovalChoice,
  type RemovalChoices,
} from "../lib/changes";
import { ApBan } from "./ApUi";
import { ChangeStatus, PlanView, Who } from "./Changes";
import { Btn, Field, ico, TextInput, Time } from "./ui";

// The request page's body, with no data fetching: the route passes the loaded request and the
// handlers. Tests draw it for each role and status.

export type ChangeData = {
  id: string;
  kind: string;
  status: string;
  appSlug?: string | null;
  repoFullName?: string | null;
  branch?: string | null;
  commitSha: string | null;
  commitMessage: string | null;
  requestedByLogin?: string | null;
  pusherLogin?: string | null;
  plan: PlanItem[];
  planHash: string;
  decidedByLogin?: string | null;
  decidedAt?: string | Date | null;
  error: string | null;
  createdAt: string | Date;
  /** Only the single-request answer has it. */
  freshness?: Freshness;
};

function Dep({
  d,
  fallbackSha,
  fallbackMessage,
}: {
  d: { commitSha: string | null; commitMessage: string | null } | null;
  fallbackSha?: string | null;
  fallbackMessage?: string | null;
}) {
  const sha = d?.commitSha ?? fallbackSha ?? null;
  const msg = d?.commitMessage ?? fallbackMessage ?? null;
  if (!d && !sha) return <span className="ap-mute">nothing</span>;
  return (
    <>
      <span className="ap-mono">{sha ? sha.slice(0, 7) : "unknown commit"}</span>{" "}
      <span className="ap-mute chg-msg">{commitTitle(msg, 120)}</span>
    </>
  );
}

export function ChangeDetailView({
  change,
  mayApprove,
  choices,
  onChoice,
  onApprove,
  onReject,
  approving,
  rejecting,
  notice,
  stale,
  onShowNew,
  errorText,
}: {
  change: ChangeData;
  /** The caller has deploy.approve in this project. */
  mayApprove: boolean;
  choices: RemovalChoices;
  onChoice: (app: string, c: RemovalChoice | undefined) => void;
  /** `confirmName` is the typed app name, set only for an undo or restore request. */
  onApprove: (confirmName?: string) => void;
  onReject: () => void;
  approving?: boolean;
  rejecting?: boolean;
  /** Said after an approve answer that sent the page back to the request (plan_changed, not_pending). */
  notice?: string | null;
  /** The request changed under the reader: the new plan has not been read yet. */
  stale?: boolean;
  onShowNew?: () => void;
  errorText?: string | null;
}) {
  const c = change;
  const pending = c.status === "pending";
  const [typed, setTyped] = useState("");
  const needsName = isReleaseKind(c.kind) && c.appSlug ? c.appSlug : null;
  const decision = canApprove({
    allowed: mayApprove,
    status: c.status,
    plan: c.plan,
    choices,
    needsName,
    typedName: typed,
  });
  const fresh = c.freshness;
  const outOfDate = pending && !!fresh?.outOfDate;
  const canDecide = mayApprove && pending && !stale;
  const canApproveNow = canDecide && !outOfDate;
  // Undo and restore requests are not about which code runs, so the live/would-run lines are left out.
  const showsDeploy = c.kind !== "push" && !isReleaseKind(c.kind);
  const sentence = c.kind !== "push" ? kindSentence(c.kind) : "";

  return (
    <>
      {notice && <ApBan tone="warn">{notice}</ApBan>}
      {stale && (
        <ApBan
          tone="warn"
          acts={
            <Btn size="sm" onClick={onShowNew}>
              Show the new plan
            </Btn>
          }
        >
          This request changed while you had it open. Read the new plan before you approve.
        </ApBan>
      )}
      {c.status === "applying" && (
        <ApBan>
          <b className="font-medium">Applying.</b>{" "}
          <span className="ap-sm">This page updates when it finishes.</span>
        </ApBan>
      )}
      {c.status === "applied" && (
        <ApBan>
          <b className="font-medium">Applied.</b>{" "}
          <span className="ap-sm">
            {c.decidedByLogin ? `Approved by ${clip(c.decidedByLogin, 60)}.` : "Applied."}
          </span>
        </ApBan>
      )}
      {c.status === "failed" && (
        <ApBan tone="bad">
          <b className="font-medium">Failed.</b>{" "}
          <span className="ap-sm">{clip(c.error, 400) || "No reason was recorded."}</span>
        </ApBan>
      )}
      {c.status === "rejected" && (
        <ApBan tone="warn">
          <b className="font-medium">Rejected</b>
          {c.decidedByLogin ? ` by ${clip(c.decidedByLogin, 60)}` : ""}. Nothing was changed.
        </ApBan>
      )}
      {c.status === "superseded" && (
        <ApBan tone="warn">
          <b className="font-medium">Replaced.</b>{" "}
          <span className="ap-sm">
            {clip(c.error, 300) || "A newer request took its place. Nothing was changed."}
          </span>
        </ApBan>
      )}
      {outOfDate && (
        <ApBan tone="bad">
          <b className="font-medium">Out of date.</b>{" "}
          <span className="ap-sm">{outOfDateText(fresh?.outOfDate ?? null)}</span>
        </ApBan>
      )}
      {pending && fresh?.olderThanLive && (
        <ApBan tone="warn">
          <b className="font-medium">This goes back to an older version.</b>{" "}
          <span className="ap-sm">
            The deployment it runs again is older than the one that is live now. That is what a
            rollback is for, but check the commits below before you approve.
          </span>
        </ApBan>
      )}
      {pending && c.error && !notice && (
        <ApBan tone="warn">
          <b className="font-medium">The plan changed.</b>{" "}
          <span className="ap-sm">{clip(c.error, 300)}</span>
        </ApBan>
      )}

      <div className="ap-card rise ap-i1">
        <dl className="ap-kv ap-kv-flush">
          <dt>From</dt>
          <dd>
            <Who change={c} />
          </dd>
          {c.commitSha && !(fresh && showsDeploy) && (
            <>
              <dt>Commit</dt>
              <dd>
                <span className="ap-mono">{c.commitSha.slice(0, 7)}</span>{" "}
                <span className="ap-mute chg-msg">{commitTitle(c.commitMessage, 160)}</span>
              </dd>
            </>
          )}
          {fresh && showsDeploy && (
            <>
              <dt>Live now</dt>
              <dd>
                <Dep d={fresh.live} />
              </dd>
              <dt>{c.kind === "build" ? "Would build" : "Would run"}</dt>
              <dd>
                {c.kind === "build" ? (
                  <Dep d={null} fallbackSha={c.commitSha} fallbackMessage={c.commitMessage} />
                ) : (
                  <Dep d={fresh.source} fallbackSha={c.commitSha} />
                )}
              </dd>
            </>
          )}
          <dt>Status</dt>
          <dd>
            <ChangeStatus status={c.status} />
          </dd>
          <dt>Asked</dt>
          <dd>
            <Time iso={c.createdAt} />
          </dd>
          {c.decidedAt && (
            <>
              <dt>Decided</dt>
              <dd>
                <Time iso={c.decidedAt} />
                {c.decidedByLogin ? ` by ${clip(c.decidedByLogin, 60)}` : ""}
              </dd>
            </>
          )}
        </dl>
      </div>

      <div className="rise ap-i2">
        <h2 className="ap-h3">What will happen</h2>
        {sentence && c.plan.length === 0 ? (
          <p className="ap-mute">{sentence}</p>
        ) : (
          <PlanView plan={c.plan} choices={choices} onChoice={onChoice} canChoose={canDecide} />
        )}
      </div>

      {errorText && (
        <p className="ap-err" role="alert">
          {errorText}
        </p>
      )}

      {pending && mayApprove && needsName && (
        <div className="rise ap-i3">
          <Field
            label={`Type ${clip(needsName, 60)} to approve`}
            error={typed !== "" && typed !== needsName}
          >
            <TextInput
              mono
              value={typed}
              autoComplete="off"
              onChange={(e) => setTyped(e.target.value)}
            />
          </Field>
        </div>
      )}

      {pending && (
        <div className="chg-bar rise ap-i3">
          {mayApprove ? (
            <>
              {!decision.ok && <span className="ap-sm">{decision.why}</span>}
              <Btn
                icon={<IconX {...ico} />}
                loading={rejecting}
                disabled={!canDecide || approving}
                onClick={onReject}
              >
                Reject
              </Btn>
              <Btn
                kind="primary"
                icon={<IconCheck {...ico} />}
                loading={approving}
                disabled={!canApproveNow || !decision.ok || rejecting}
                onClick={() => onApprove(needsName ? typed : undefined)}
              >
                Approve
              </Btn>
            </>
          ) : (
            <span className="ap-sm">
              Waiting for a project admin. You can see its status here, but you can't decide it.
            </span>
          )}
        </div>
      )}
    </>
  );
}
