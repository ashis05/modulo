import { useMutation, useQueryClient } from "@tanstack/react-query";
import { useEffect, useState } from "react";
import { api, unwrap } from "../lib/api";
import { ApiFailure, errorMessage } from "../lib/errors";
import { ACTION_ERRORS, formatBytes } from "../lib/releases";
import { Modal } from "./Dialog";
import { Banner, Btn, Field, TextInput } from "./ui";

// The two rollback dialogs. Both use the typed-name pattern of app deletion: the
// confirm button stays disabled until the app's name is typed exactly. Someone without
// deploy.approve gets "request" wording: the API files a request for an admin instead of running.

/** The typed name must be the app's slug, exactly. */
export const nameMatches = (typed: string, app: string) => typed === app;

/** The confirm button of the restore dialog: the name, and the "I understand" box. */
export const restoreReady = (typed: string, app: string, understood: boolean) =>
  nameMatches(typed, app) && understood;

export function actionError(e: unknown): string {
  if (e instanceof ApiFailure && ACTION_ERRORS[e.code]) return ACTION_ERRORS[e.code] as string;
  return errorMessage(e);
}

// ---- the two calls ---------------------------------------------------------------------------

/** What POST /releases/rollback and /releases/restore answer with. */
export type ActionResult =
  | { runId: string }
  | { requested: true; changeId: string; created: boolean };

export function useReleaseActions(slug: string, app: string) {
  const qc = useQueryClient();
  const refresh = () =>
    Promise.all([
      qc.invalidateQueries({ queryKey: ["project", slug, "apps", app, "releases"] }),
      qc.invalidateQueries({ queryKey: ["project", slug, "migrations"] }),
      qc.invalidateQueries({ queryKey: ["project", slug, "changes"] }),
    ]);
  const undo = useMutation({
    mutationFn: (confirmName: string): Promise<ActionResult> =>
      unwrap(
        api.projects[":slug"].apps[":app"].releases.rollback.$post({
          param: { slug, app },
          json: { confirmName },
        }),
      ) as Promise<ActionResult>,
    onSuccess: refresh,
  });
  const restore = useMutation({
    mutationFn: (v: { confirmName: string; snapshotId: string }): Promise<ActionResult> =>
      unwrap(
        api.projects[":slug"].apps[":app"].releases.restore.$post({
          param: { slug, app },
          json: v,
        }),
      ) as Promise<ActionResult>,
    onSuccess: refresh,
  });
  return { undo, restore };
}
export type ReleaseActions = ReturnType<typeof useReleaseActions>;

// ---- Undo last migration ---------------------------------------------------------------------

export function UndoBody({
  app,
  command,
  approver,
  typed,
  onTyped,
}: {
  app: string;
  command: string | null;
  approver: boolean;
  typed: string;
  onTyped: (v: string) => void;
}) {
  return (
    <>
      <p className="ap-sm ap-gap-b">
        This runs the app's rollback command once, in a one-off container with the app's
        environment:
      </p>
      <pre className="ap-cmd ap-gap-b">
        <code>{command ?? "(no rollback command is set)"}</code>
      </pre>
      <div className="ap-gap-b">
        <Banner tone="run">
          <b>The app keeps running</b> while the command runs, and it is not restarted. The code
          that is running may expect the migration that was undone.
        </Banner>
      </div>
      {!approver && (
        <p className="ap-sm ap-gap-b">A project admin has to approve this before it runs.</p>
      )}
      <Field label={`Type ${app} to confirm`}>
        <TextInput
          mono
          value={typed}
          autoComplete="off"
          onChange={(e) => onTyped(e.target.value)}
        />
      </Field>
    </>
  );
}

export function UndoDialog({
  open,
  onClose,
  app,
  command,
  approver,
  action,
}: {
  open: boolean;
  onClose: () => void;
  app: string;
  command: string | null;
  approver: boolean;
  action: ReleaseActions["undo"];
}) {
  const [typed, setTyped] = useState("");
  const reset = action.reset;
  useEffect(() => {
    if (!open) {
      setTyped("");
      reset();
    }
  }, [open, reset]);
  return (
    <Modal
      open={open}
      onOpenChange={(o) => {
        if (!o) onClose();
      }}
      title={approver ? "Undo the last migration?" : "Request to undo the last migration?"}
      footer={
        <>
          <Btn kind="ghost" onClick={onClose}>
            Cancel
          </Btn>
          <Btn
            kind="danger"
            loading={action.isPending}
            disabled={!nameMatches(typed, app) || command === null}
            onClick={() => action.mutate(typed, { onSuccess: onClose })}
          >
            {approver ? "Undo last migration" : "Request undo"}
          </Btn>
        </>
      }
    >
      <UndoBody app={app} command={command} approver={approver} typed={typed} onTyped={setTyped} />
      {action.error && (
        <p className="ap-err" role="alert">
          {actionError(action.error)}
        </p>
      )}
    </Modal>
  );
}

// ---- Restore database ------------------------------------------------------------------------

export type RestoreTarget = {
  id: string;
  database: string;
  createdAt: string | Date;
  bytes: number | null;
  linkedApps: string[];
};

const when = (d: string | Date) => new Date(d).toLocaleString();

export function RestoreBody({
  app,
  target,
  approver,
  typed,
  onTyped,
  understood,
  onUnderstood,
}: {
  app: string;
  target: RestoreTarget;
  approver: boolean;
  typed: string;
  onTyped: (v: string) => void;
  understood: boolean;
  onUnderstood: (v: boolean) => void;
}) {
  const at = when(target.createdAt);
  // Every app linked to the database stops, this one included; show them all, by name.
  const stopped = target.linkedApps.includes(app) ? target.linkedApps : [app, ...target.linkedApps];
  return (
    <>
      <p className="ap-sm ap-gap-b">
        The database <span className="ap-mono">{target.database}</span> goes back to how it was at{" "}
        <b>{at}</b> ({formatBytes(target.bytes)}). <b>Everything written since then is lost.</b> A
        copy of the current data is saved first; if that copy fails, nothing is restored.
      </p>
      <div className="ap-gap-b">
        <Banner tone="bad">
          <b>These apps will be stopped</b> while it restores, and started again afterwards:{" "}
          {stopped.map((n, i) => (
            <span key={n}>
              {i > 0 && ", "}
              <span className="ap-mono">{n}</span>
            </span>
          ))}
          .
        </Banner>
      </div>
      {!approver && (
        <p className="ap-sm ap-gap-b">A project admin has to approve this before it runs.</p>
      )}
      <label className="row ap-gap-b">
        <input
          type="checkbox"
          checked={understood}
          onChange={(e) => onUnderstood(e.target.checked)}
        />
        <span>I understand data written since {at} will be lost</span>
      </label>
      <Field label={`Type ${app} to confirm`}>
        <TextInput
          mono
          value={typed}
          autoComplete="off"
          onChange={(e) => onTyped(e.target.value)}
        />
      </Field>
    </>
  );
}

export function RestoreDialog({
  target,
  onClose,
  app,
  approver,
  action,
}: {
  target: RestoreTarget | null;
  onClose: () => void;
  app: string;
  approver: boolean;
  action: ReleaseActions["restore"];
}) {
  const [typed, setTyped] = useState("");
  const [understood, setUnderstood] = useState(false);
  const id = target?.id;
  const reset = action.reset;
  // biome-ignore lint/correctness/useExhaustiveDependencies: start clean for each snapshot
  useEffect(() => {
    setTyped("");
    setUnderstood(false);
    reset();
  }, [id, reset]);
  return (
    <Modal
      open={target !== null}
      onOpenChange={(o) => {
        if (!o) onClose();
      }}
      title={approver ? "Restore the database?" : "Request to restore the database?"}
      footer={
        <>
          <Btn kind="ghost" onClick={onClose}>
            Cancel
          </Btn>
          <Btn
            kind="danger"
            loading={action.isPending}
            disabled={!target || !restoreReady(typed, app, understood)}
            onClick={() =>
              target &&
              action.mutate({ confirmName: typed, snapshotId: target.id }, { onSuccess: onClose })
            }
          >
            {approver ? "Restore database" : "Request restore"}
          </Btn>
        </>
      }
    >
      {target && (
        <RestoreBody
          app={app}
          target={target}
          approver={approver}
          typed={typed}
          onTyped={setTyped}
          understood={understood}
          onUnderstood={setUnderstood}
        />
      )}
      {action.error && (
        <p className="ap-err" role="alert">
          {actionError(action.error)}
        </p>
      )}
    </Modal>
  );
}
