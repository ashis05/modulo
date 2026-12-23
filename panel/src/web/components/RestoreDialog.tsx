import { IconAlertTriangle, IconCheck, IconKey } from "@tabler/icons-react";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { Link } from "@tanstack/react-router";
import { useEffect, useRef, useState } from "react";
import { isAgeIdentity } from "../lib/agekey";
import {
  type BackupItem,
  laptopCommands,
  RESTORE_WORD,
  restoreErrorText,
  restoreQuery,
  startRestore,
} from "../lib/backups";
import { errorMessage } from "../lib/errors";
import { Modal } from "./Dialog";
import { Banner, Btn, Field, ico, TextInput } from "./ui";

// Restore one backup into a NEW scratch database.
//
// The private key is pasted into the textarea, checked for shape, sealed to the
// agent's public key in this browser and sent sealed. It is read from the textarea
// at the moment of sending and never stored in React state, the query cache,
// storage or a URL: the textarea is cleared as soon as the request has gone out,
// and a failed or finished restore never offers the key back.
export function RestoreDialog({
  slug,
  backup,
  onClose,
}: {
  slug: string;
  backup: BackupItem | null;
  onClose: () => void;
}) {
  const qc = useQueryClient();
  const keyRef = useRef<HTMLTextAreaElement>(null);
  const [typed, setTyped] = useState("");
  const [keyShape, setKeyShape] = useState<boolean | null>(null);
  const [restoreId, setRestoreId] = useState<string | null>(null);

  // A fresh dialog for each backup: nothing carries over.
  const id = backup?.id;
  // biome-ignore lint/correctness/useExhaustiveDependencies: reset only when another backup is picked
  useEffect(() => {
    setTyped("");
    setKeyShape(null);
    setRestoreId(null);
    if (keyRef.current) keyRef.current.value = "";
  }, [id]);

  const start = useMutation({
    mutationFn: async () => {
      const el = keyRef.current;
      const key = el?.value ?? "";
      if (!backup) throw new Error("no backup");
      try {
        return await startRestore(slug, backup.id, key);
      } finally {
        // Gone from the page whether it worked or not.
        if (el) el.value = "";
        setKeyShape(null);
      }
    },
    onSuccess: (r) => setRestoreId(r.restoreId),
  });

  const progress = useQuery({
    ...restoreQuery(slug, restoreId ?? "00000000-0000-0000-0000-000000000000"),
    enabled: !!restoreId,
  });
  const p = progress.data;
  const finished = p?.status === "done" || p?.status === "failed";
  useEffect(() => {
    if (finished) {
      void qc.invalidateQueries({ queryKey: ["project", slug, "databases"] });
      void qc.invalidateQueries({ queryKey: ["project", slug, "restores", restoreId] });
    }
  }, [finished, qc, slug, restoreId]);

  function close() {
    if (keyRef.current) keyRef.current.value = "";
    start.reset();
    onClose();
  }

  const ready = typed === RESTORE_WORD && keyShape === true;
  const working = !!restoreId && !finished;

  return (
    <Modal
      open={!!backup}
      onOpenChange={(o) => {
        if (!o && !working) close();
      }}
      title="Restore into a new database"
      description="The backup is restored into a brand new database next to the others. Nothing that exists now is changed. If it fails after that database was made, modulo removes the empty database and tries again, up to 3 times."
      wide
      footer={
        restoreId ? (
          <Btn onClick={close} disabled={working}>
            {working ? "Working…" : "Close"}
          </Btn>
        ) : (
          <>
            <Btn onClick={close}>Cancel</Btn>
            <Btn
              kind="primary"
              icon={<IconKey {...ico} />}
              loading={start.isPending}
              disabled={!ready}
              onClick={() => start.mutate()}
            >
              Restore
            </Btn>
          </>
        )
      }
    >
      {backup && (
        <div className="stack" style={{ gap: 12 }}>
          <p className="sm">
            Restoring the {backup.kind} backup of <b className="mono">{backup.databaseSlug}</b>{" "}
            {backup.finishedAt ? `from ${new Date(backup.finishedAt).toLocaleString()}` : ""}. It
            was encrypted to the key with fingerprint{" "}
            <b className="mono">{backup.recipientFingerprint ?? "unknown"}</b>.
          </p>
          {!restoreId && (
            <>
              <Field
                label="Private key"
                hint={
                  keyShape === false
                    ? "That isn't a valid age private key. Paste the whole secret line from your key file."
                    : "Paste the private key for this backup. It is sealed in your browser to the agent's key, used once and thrown away. modulo never stores it."
                }
                error={keyShape === false}
              >
                <textarea
                  ref={keyRef}
                  className="input mono"
                  rows={3}
                  spellCheck={false}
                  autoComplete="off"
                  autoCapitalize="off"
                  placeholder="Paste the private key"
                  maxLength={400}
                  onChange={async (e) => {
                    const v = e.target.value;
                    setKeyShape(v.trim() === "" ? null : await isAgeIdentity(v));
                  }}
                />
              </Field>
              <Field label={`Type ${RESTORE_WORD} to confirm`}>
                <TextInput
                  mono
                  value={typed}
                  autoComplete="off"
                  maxLength={40}
                  onChange={(e) => setTyped(e.target.value)}
                />
              </Field>
              {start.error && <Banner tone="bad">{errorMessage(start.error)}</Banner>}
            </>
          )}
          {restoreId && <Progress slug={slug} loading={progress.isPending} p={p} />}
          <details className="sm">
            <summary>Restore on your own computer, without modulo</summary>
            <pre className="mono sm" style={{ whiteSpace: "pre-wrap", marginTop: 8 }}>
              {laptopCommands()}
            </pre>
          </details>
        </div>
      )}
    </Modal>
  );
}

function Progress({
  slug,
  p,
  loading,
}: {
  slug: string;
  p: import("../lib/backups").RestoreProgress | undefined;
  loading: boolean;
}) {
  if (loading || !p || p.phase === "queued") {
    return <Banner tone="run">Waiting for the agent to pick it up…</Banner>;
  }
  if (p.phase === "verifying") {
    return (
      <Banner tone="run">
        <b>Verifying.</b> Checking the file and the key against the bucket. Nothing is created until
        this passes.
      </Banner>
    );
  }
  if (p.phase === "preparing") {
    return (
      <Banner tone="run">
        <b>
          Attempt {p.attempt} of {p.maxAttempts}.
        </b>{" "}
        {p.attempt > 1 ? "The last attempt failed and its empty database was removed. " : ""}
        Creating a fresh database for the restore…
      </Banner>
    );
  }
  if (p.phase === "applying") {
    return (
      <Banner tone="run">
        <b>
          Applying (attempt {p.attempt} of {p.maxAttempts}).
        </b>{" "}
        The new database <span className="mono">{p.database?.slug ?? ""}</span> is being filled.
        This can take a while for a large backup. If it fails, the empty database is removed and the
        restore tries again.
      </Banner>
    );
  }
  if (p.phase === "done") {
    return (
      <Banner tone="ok" icon={<IconCheck {...ico} />}>
        <b>Restored.</b>{" "}
        {p.database ? (
          <>
            The data is in the new database{" "}
            <Link
              to="/projects/$slug/databases/$db"
              params={{ slug, db: p.database.slug }}
              className="mono"
            >
              {p.database.slug}
            </Link>
            . Look it over, then delete it when you're done.
          </>
        ) : (
          "The new database is in the databases list."
        )}
      </Banner>
    );
  }
  return (
    <Banner tone="bad" icon={<IconAlertTriangle {...ico} />}>
      <b>The restore failed.</b> {restoreErrorText(p.errorCode)}
      {p.attempt > 0 && (
        <>
          {" "}
          {p.errorCode === "interrupted"
            ? "No retry was possible."
            : `It tried ${p.attempt} of ${p.maxAttempts} times.`}
        </>
      )}
      {p.scratchRemoved && " The empty scratch database was removed."}
      {p.database && (
        <>
          {" "}
          The new database <span className="mono">{p.database.slug}</span> was left empty and could
          not be removed automatically: delete it from the databases list.
        </>
      )}
    </Banner>
  );
}
