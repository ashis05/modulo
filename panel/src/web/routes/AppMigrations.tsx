import { IconArrowBackUp, IconDatabaseImport, IconHistory, IconRestore } from "@tabler/icons-react";
import { useInfiniteQuery, useMutation, useQuery } from "@tanstack/react-query";
import { Link } from "@tanstack/react-router";
import { Fragment, useState } from "react";
import { ApBan, ApEmpty, ApTable, ApTableSkeleton } from "../components/ApUi";
import { duration, LogPane, shortSha } from "../components/Build";
import { Gated } from "../components/Gated";
import {
  type ReleaseActions,
  RestoreDialog,
  type RestoreTarget,
  UndoDialog,
  useReleaseActions,
} from "../components/ReleaseDialogs";
import { RequestedNotice } from "../components/Requested";
import { Select } from "../components/Select";
import { Banner, Btn, cx, ErrorBanner, ico, PageHeader, Time } from "../components/ui";
import { useProjectAccess } from "../lib/access";
import { ApiFailure, errorMessage } from "../lib/errors";
import {
  ACTION_ERRORS,
  type AppliedAnswer,
  databasesOf,
  formatBytes,
  kindLabel,
  readApplied,
  releaseStateQuery,
  releasesQuery,
  runErrorText,
  runLogQuery,
  runStatusLabel,
  runStatusShape,
  snapshotsQuery,
  toolLabel,
} from "../lib/releases";
import { useTitle } from "../lib/title";

// An app's Migrations tab. Release runs (and the output of each), what the database
// says it has applied, snapshots, and the two rollback actions. The page only hides or disables
// what the API would refuse; every action goes through the API's role check.

export function RunStatus({ status }: { status: string }) {
  return (
    <span className={cx("st", runStatusShape(status))}>
      <i aria-hidden="true" />
      {runStatusLabel(status)}
    </span>
  );
}

const RUN_COLS = [
  "Status",
  "What",
  "Commit",
  { h: "Command", cls: "grow hide-narrow" },
  { h: "Took", cls: "hide-narrow" },
  "When",
  { h: "", cls: "r" },
];

/** The output of one run, read on demand and polled while the run is not finished. */
function RunLog({ slug, app, id, kind }: { slug: string; app: string; id: string; kind: string }) {
  const q = useQuery(runLogQuery(slug, app, id, true));
  if (q.error) return <ErrorBanner error={q.error} retry={() => void q.refetch()} />;
  if (!q.data) return <p className="ap-mute ap-runlog">Loading the log…</p>;
  if (q.data.lines.length === 0)
    return (
      <p className="ap-mute ap-runlog">
        {kind === "release"
          ? "This release has no output of its own yet. It is part of the deployment's log."
          : "No output yet."}
      </p>
    );
  return (
    <div className="ap-runlog">
      <LogPane
        label={`${kindLabel(kind)} log`}
        lines={q.data.lines}
        ended={q.data.finished ? { status: "finished", error: null } : null}
        failed={false}
        endText={() => "End of output"}
      />
    </div>
  );
}

export function RunsSection({ slug, app }: { slug: string; app: string }) {
  const list = useInfiniteQuery(releasesQuery(slug, app));
  const [open, setOpen] = useState<string | null>(null);
  const runs = list.data?.pages.flatMap((p) => p.runs) ?? [];
  return (
    <section className="ap-sec rise ap-i1" aria-labelledby="mig-runs">
      <div>
        <h2 id="mig-runs">Release runs</h2>
        <p className="desc">
          What ran before each deploy, and every undo or restore. The output is redacted when it is
          saved.
        </p>
      </div>
      <div className="ap-sec-body">
        {list.error ? (
          <ErrorBanner error={list.error} retry={() => void list.refetch()} />
        ) : list.isPending ? (
          <ApTableSkeleton cols={RUN_COLS} />
        ) : runs.length === 0 ? (
          <ApEmpty title="No runs yet">
            Set a release command in the app's settings. It runs before each deploy and shows up
            here.
          </ApEmpty>
        ) : (
          <>
            <ApTable cols={RUN_COLS} label="Release runs">
              {runs.map((r) => {
                const err = runErrorText(r.errorCode);
                return (
                  <Fragment key={r.id}>
                    <tr>
                      <td>
                        <RunStatus status={r.status} />
                      </td>
                      <td>
                        {kindLabel(r.kind)}
                        {r.requestedByLogin && (
                          <span className="ap-mute">
                            {" "}
                            · {r.requestedByLogin}
                            {r.viaRequest && " (approved)"}
                          </span>
                        )}
                      </td>
                      <td>
                        {r.deploymentId ? (
                          <Link
                            to="/projects/$slug/apps/$app/deployments/$id"
                            params={{ slug, app, id: r.deploymentId }}
                            className="sha"
                          >
                            {shortSha(r.commitSha)}
                          </Link>
                        ) : (
                          <span className="ap-mute">—</span>
                        )}
                      </td>
                      <td className="trunc hide-narrow">
                        <span className="ap-mono ap-sm">{r.command ?? "—"}</span>
                        {err && <div className="ap-sm ap-mute">{err}</div>}
                      </td>
                      <td className="sm ap-num hide-narrow">
                        {r.startedAt && r.finishedAt ? duration(r.startedAt, r.finishedAt) : "—"}
                        {r.exitCode !== null && r.exitCode !== 0 && (
                          <span className="ap-mute"> · exit {r.exitCode}</span>
                        )}
                      </td>
                      <td className="sm">
                        <Time iso={r.createdAt} />
                      </td>
                      <td className="r">
                        {r.hasLog && (
                          <Btn
                            size="sm"
                            aria-expanded={open === r.id}
                            onClick={() => setOpen(open === r.id ? null : r.id)}
                          >
                            {open === r.id ? "Hide log" : "Log"}
                          </Btn>
                        )}
                      </td>
                    </tr>
                    {open === r.id && (
                      <tr>
                        <td colSpan={RUN_COLS.length}>
                          <RunLog slug={slug} app={app} id={r.id} kind={r.kind} />
                        </td>
                      </tr>
                    )}
                  </Fragment>
                );
              })}
            </ApTable>
            {list.hasNextPage && (
              <div>
                <Btn
                  size="sm"
                  loading={list.isFetchingNextPage}
                  onClick={() => void list.fetchNextPage()}
                >
                  Show older runs
                </Btn>
              </div>
            )}
          </>
        )}
      </div>
    </section>
  );
}

/** What the database says it has applied: read on a button, because it queries the database. */
export function AppliedSection({
  slug,
  app,
  canRead,
  needs,
  databases,
}: {
  slug: string;
  app: string;
  canRead: boolean;
  needs: string | undefined;
  databases: string[];
}) {
  const [picked, setPicked] = useState<string>("");
  const read = useMutation<AppliedAnswer, Error, string | undefined>({
    mutationFn: (database) => readApplied(slug, app, database),
  });
  const choices = databasesOf(read.error);
  const wanted = picked || (databases.length === 1 ? databases[0] : undefined);
  const options = (choices.length ? choices : databases).map((d) => ({ value: d, label: d }));
  const err = read.error;
  const msg =
    err instanceof ApiFailure && choices.length
      ? "This app has more than one database. Pick which one to read."
      : err instanceof ApiFailure && ACTION_ERRORS[err.code]
        ? ACTION_ERRORS[err.code]
        : err
          ? errorMessage(err)
          : null;
  const result = read.data;
  return (
    <section className="ap-sec rise ap-i2" aria-labelledby="mig-applied">
      <div>
        <h2 id="mig-applied">Applied migrations</h2>
        <p className="desc">
          What the database's own migration table says. Read on request: it asks the database, so it
          needs the developer role.
        </p>
      </div>
      <div className="ap-sec-body">
        <div className="row">
          {options.length > 1 && (
            <Select
              label="Database"
              value={wanted ?? ""}
              onValueChange={setPicked}
              options={options}
              placeholder="Pick a database"
            />
          )}
          <Gated allowed={canRead} needs={needs}>
            <Btn
              icon={<IconDatabaseImport {...ico} />}
              disabled={!canRead || (options.length > 1 && !wanted)}
              loading={read.isPending}
              onClick={() => read.mutate(wanted)}
            >
              Read migrations
            </Btn>
          </Gated>
        </div>
        {msg && (
          <p className="ap-err" role="alert">
            {msg}
          </p>
        )}
        {result && <AppliedList answer={result} />}
      </div>
    </section>
  );
}

export function AppliedList({ answer }: { answer: AppliedAnswer }) {
  const a = answer.applied;
  if (!a.recognized) {
    return (
      <ApEmpty title="No migration table recognized">
        {a.unreadable.length > 0
          ? `The table of ${a.unreadable.map(toolLabel).join(", ")} exists but could not be read.`
          : `Nothing in ${answer.database} looks like a known migration tool's table.`}
      </ApEmpty>
    );
  }
  return (
    <div>
      <p className="ap-sm">
        <span className="ap-mono">{answer.database}</span> · {a.tools.map(toolLabel).join(", ")}
        {a.truncated && " · newest only"}
      </p>
      {a.migrations.length === 0 ? (
        <p className="ap-mute">No migrations are recorded yet.</p>
      ) : (
        <ApTable
          cols={["Tool", { h: "Migration", cls: "grow" }, "Applied"]}
          label="Applied migrations"
        >
          {a.migrations.map((m, i) => (
            // biome-ignore lint/suspicious/noArrayIndexKey: names can repeat across tools; the list never reorders
            <tr key={i}>
              <td className="sm">{toolLabel(m.tool)}</td>
              <td className="trunc ap-mono ap-sm">{m.name}</td>
              <td className="sm">{m.applied_at ? <Time iso={m.applied_at} /> : "—"}</td>
            </tr>
          ))}
        </ApTable>
      )}
    </div>
  );
}

export function SnapshotsSection({
  slug,
  app,
  canAct,
  needs,
  approver,
  busy,
  onRestore,
}: {
  slug: string;
  app: string;
  canAct: boolean;
  needs: string | undefined;
  approver: boolean;
  busy: boolean;
  onRestore: (t: RestoreTarget) => void;
}) {
  const q = useQuery(snapshotsQuery(slug, app));
  const cols = ["Taken", "Database", "Kind", "Size", "Status", { h: "", cls: "r" }];
  return (
    <section className="ap-sec rise ap-i3" aria-labelledby="mig-snaps">
      <div>
        <h2 id="mig-snaps">Snapshots</h2>
        <p className="desc">
          A copy of the database taken before each release, kept encrypted on the server. The last
          few are kept. This is not a backup.
        </p>
      </div>
      <div className="ap-sec-body">
        {q.error ? (
          <ErrorBanner error={q.error} retry={() => void q.refetch()} />
        ) : q.isPending ? (
          <ApTableSkeleton cols={cols} />
        ) : q.data.snapshots.length === 0 ? (
          <ApEmpty title="No snapshots yet">
            A snapshot is taken before a release command runs on an app with a Postgres database.
          </ApEmpty>
        ) : (
          <ApTable cols={cols} label="Snapshots">
            {q.data.snapshots.map((s) => (
              <tr key={s.id}>
                <td className="sm">
                  <Time iso={s.createdAt} />
                </td>
                <td className="ap-mono ap-sm">{s.database}</td>
                <td className="sm">
                  {s.kind === "pre_release" ? "Before a release" : "Before a restore"}
                </td>
                <td className="sm ap-num">{formatBytes(s.bytes)}</td>
                <td className="sm">{s.status.replaceAll("_", " ")}</td>
                <td className="r">
                  {s.restorable && (
                    <Gated allowed={canAct} needs={needs}>
                      <Btn
                        size="sm"
                        icon={<IconRestore {...ico} />}
                        disabled={!canAct || busy}
                        onClick={() =>
                          onRestore({
                            id: s.id,
                            database: s.database,
                            createdAt: s.createdAt,
                            bytes: s.bytes,
                            linkedApps: s.linkedApps,
                          })
                        }
                      >
                        {approver ? "Restore" : "Request restore"}
                      </Btn>
                    </Gated>
                  )}
                </td>
              </tr>
            ))}
          </ApTable>
        )}
      </div>
    </section>
  );
}

export function AppMigrations({ slug, app }: { slug: string; app: string }) {
  useTitle("Migrations");
  const access = useProjectAccess(slug);
  const state = useQuery(releaseStateQuery(slug, app));
  const actions: ReleaseActions = useReleaseActions(slug, app);
  const [undoOpen, setUndoOpen] = useState(false);
  const [restoreTarget, setRestoreTarget] = useState<RestoreTarget | null>(null);
  const approver = access.can("deploy.approve");
  const canAct = access.can("deploy.trigger");
  const s = state.data;
  // One action at a time: block the buttons while one runs or one is asked for.
  const busy = !!s?.action || (s?.deployInProgress ?? false);
  const waiting = s?.pendingRequests ?? [];

  return (
    <>
      <PageHeader
        label="migrations"
        title="Migrations"
        sub={
          <span>
            The release command runs before each deploy. Here you can see what it did, what the
            database has applied, and go back one step.
          </span>
        }
      />
      <RequestedNotice slug={slug} data={actions.undo.data ?? actions.restore.data} />
      {s?.action && (
        <div className="ap-gap-b">
          <Banner tone="run" icon={<IconHistory {...ico} />}>
            <b>{kindLabel(s.action.kind)}</b> is{" "}
            {s.action.status === "queued" ? "waiting to start" : "running"}. Other actions are
            paused until it ends.
          </Banner>
        </div>
      )}
      {waiting.length > 0 && (
        <div className="ap-gap-b">
          <ApBan>
            {waiting.length === 1 ? "A request is" : `${waiting.length} requests are`} waiting for a
            project admin.{" "}
            {waiting.map((w) => (
              <Link
                key={w.id}
                to="/projects/$slug/approvals/$id"
                params={{ slug, id: w.id }}
                className="link-inline"
              >
                {w.kind === "release_rollback" ? "See the undo request" : "See the restore request"}
              </Link>
            ))}
          </ApBan>
        </div>
      )}
      {state.error && <ErrorBanner error={state.error} retry={() => void state.refetch()} />}

      <RunsSection slug={slug} app={app} />
      <AppliedSection
        slug={slug}
        app={app}
        canRead={access.can("database.read")}
        needs={access.needs("database.read")}
        databases={s?.databases ?? []}
      />
      <SnapshotsSection
        slug={slug}
        app={app}
        canAct={canAct}
        needs={access.needs("deploy.trigger")}
        approver={approver}
        busy={busy}
        onRestore={setRestoreTarget}
      />

      <section className="ap-sec rise ap-i3" aria-labelledby="mig-undo">
        <div>
          <h2 id="mig-undo">Undo last migration</h2>
          <p className="desc">
            Runs the app's rollback command once. The app keeps running while it does.
          </p>
        </div>
        <div className="ap-sec-body">
          {s?.rollbackCommand ? (
            <pre className="ap-cmd">
              <code>{s.rollbackCommand}</code>
            </pre>
          ) : (
            <p className="ap-mute">
              This app has no rollback command. Set one in the app's{" "}
              <Link
                to="/projects/$slug/apps/$app/settings"
                params={{ slug, app }}
                className="link-inline"
              >
                settings
              </Link>
              .
            </p>
          )}
          {s && !s.hasLive && s.rollbackCommand && (
            <p className="ap-mute">Nothing is live yet, so there is nothing to undo.</p>
          )}
          <div>
            <Gated allowed={canAct} needs={access.needs("deploy.trigger")}>
              <Btn
                kind="danger"
                icon={<IconArrowBackUp {...ico} />}
                disabled={!canAct || busy || !s?.rollbackCommand || !s.hasLive}
                onClick={() => setUndoOpen(true)}
              >
                {approver ? "Undo last migration" : "Request undo"}
              </Btn>
            </Gated>
          </div>
        </div>
      </section>

      <UndoDialog
        open={undoOpen}
        onClose={() => setUndoOpen(false)}
        app={app}
        command={s?.rollbackCommand ?? null}
        approver={approver}
        action={actions.undo}
      />
      <RestoreDialog
        target={restoreTarget}
        onClose={() => setRestoreTarget(null)}
        app={app}
        approver={approver}
        action={actions.restore}
      />
    </>
  );
}
