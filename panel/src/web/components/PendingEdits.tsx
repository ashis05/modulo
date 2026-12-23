import { MAX_BATCH_EDITS } from "@shared/editSql";
import { IconAlertTriangle, IconCheck } from "@tabler/icons-react";
import { Modal } from "./Dialog";
import { Banner, Btn, ico } from "./ui";

// The bottom bar of the editable grid and the review dialog that comes from it.
// The statements shown are produced by the same builder the API uses (shared/editSql.ts), with
// the parameters filled in, so what the user reviews is exactly what runs.

export function pendingLabel(changes: number): string {
  return `${changes} ${changes === 1 ? "change" : "changes"}`;
}

export function PendingBar({
  changes,
  rows,
  busy,
  onDiscard,
  onReview,
}: {
  changes: number;
  rows: number;
  busy: boolean;
  onDiscard: () => void;
  onReview: () => void;
}) {
  if (changes === 0) return null;
  const over = rows > MAX_BATCH_EDITS;
  return (
    <section className="pend" aria-label="Pending changes">
      <span className="pend-n num">
        <b>{pendingLabel(changes)}</b>
        <span aria-hidden="true"> · </span>
        <span className="pend-sub">
          {rows} {rows === 1 ? "row" : "rows"}
        </span>
      </span>
      {over && (
        <span className="pend-over" role="alert">
          Apply works on up to {MAX_BATCH_EDITS} rows at a time: discard or apply some first.
        </span>
      )}
      <span className="pend-acts">
        <Btn size="sm" onClick={onDiscard} disabled={busy}>
          Discard
        </Btn>
        <Btn size="sm" kind="primary" onClick={onReview} disabled={busy || over}>
          Review &amp; apply
        </Btn>
      </span>
    </section>
  );
}

// The content of the review dialog, apart from the dialog shell so it can be rendered alone.
export function ReviewBody({
  summary,
  statements,
  failure,
}: {
  summary: string;
  statements: string[];
  failure: string | null;
}) {
  return (
    <div className="stack rv">
      <p className="rv-sum">{summary}</p>
      {failure && (
        <Banner tone="bad" icon={<IconAlertTriangle {...ico} />}>
          {failure}
        </Banner>
      )}
      <ol className="rv-sql" aria-label="The statements that will run">
        {statements.map((s, i) => (
          // The list is fixed for the dialog's lifetime and has no ids; the position is the identity.
          // biome-ignore lint/suspicious/noArrayIndexKey: see above
          <li key={i}>
            <code>{s}</code>
          </li>
        ))}
      </ol>
      <p className="rv-note faint">
        These run together as one transaction. If any statement fails, or a row has changed since
        you loaded it, nothing is applied and your edits stay here. Values are sent as parameters;
        the text above only shows them in place.
      </p>
    </div>
  );
}

export function ReviewDialog({
  open,
  onOpenChange,
  summary,
  statements,
  failure,
  busy,
  onApply,
}: {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  summary: string;
  statements: string[];
  failure: string | null;
  busy: boolean;
  onApply: () => void;
}) {
  return (
    <Modal
      open={open}
      onOpenChange={(o) => {
        if (!busy) onOpenChange(o);
      }}
      title="Review changes"
      description="This is the exact SQL that will run."
      wide
      footer={
        <>
          <Btn onClick={() => onOpenChange(false)} disabled={busy}>
            Back to editing
          </Btn>
          <Btn
            kind="primary"
            icon={<IconCheck {...ico} />}
            loading={busy}
            disabled={statements.length === 0}
            onClick={onApply}
          >
            Apply
          </Btn>
        </>
      }
    >
      <ReviewBody summary={summary} statements={statements} failure={failure} />
    </Modal>
  );
}
