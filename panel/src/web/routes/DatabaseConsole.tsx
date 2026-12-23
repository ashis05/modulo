import type { DbResultBody } from "@shared/contracts";
import {
  IconCircleX,
  IconDownload,
  IconInfoCircle,
  IconLock,
  IconPlayerPlay,
  IconPlayerStop,
  IconShieldCheck,
  IconTable,
} from "@tabler/icons-react";
import { useEffect, useRef, useState } from "react";
import { ConfirmWrite } from "../components/ConfirmWrite";
import { GridSheet } from "../components/GridSheet";
import { SqlEditor } from "../components/SqlEditor";
import { Banner, Btn, cx, ico, PageHeader, Tag } from "../components/ui";
import { WritesOnBanner, WriteToggle } from "../components/WriteToggle";
import { captureRun, META_HELP, planRun, type RunPlan } from "../lib/consoleRun";
import { takeConsoleSql } from "../lib/consoleSql";
import {
  DbRequestError,
  dbErrorMessage,
  formatCount,
  type RunState,
  useDbRun,
} from "../lib/dbRequest";
import { downloadCsv } from "../lib/download";
import { toCsv } from "../lib/gridModel";

const MAX_ROWS = 1000;

// Postgres read-only refusals: 25006 read_only_sql_transaction, 42501 insufficient_privilege.
const READ_REFUSED = new Set(["25006", "42501"]);

const failureCode = (e: unknown): string => (e instanceof DbRequestError ? e.code : "");

type Part = Pick<DbResultBody, "columns" | "rows" | "truncated" | "row_count" | "command">;

// One result: the count line, then the same grid the Tables page uses, read-only. Windowed
// (always, see GridSheet), because a console answer can be 1000 rows. A command that returns no
// columns is one line with its tag; a query that matched nothing is the empty card.
function PartView({
  part,
  label,
  ms,
  name,
}: {
  part: Part;
  label: string;
  ms?: number;
  name: string;
}) {
  const rows = part.rows ?? [];
  const columns = part.columns ?? [];
  if (columns.length === 0) {
    return (
      <div className="card resn" role="status">
        <span className="st ready">
          <i aria-hidden="true" />
          <b>{part.command ?? "Done"}</b>
        </span>
        {ms !== undefined && <span className="mono sm">{ms} ms</span>}
      </div>
    );
  }
  if (rows.length === 0) {
    return (
      <div className="card empty6" role="status">
        <div className="ei">
          <IconTable {...ico} />
        </div>
        <b>No rows returned</b>
        <p>
          The query ran{ms !== undefined ? ` in ${ms} ms` : ""} and matched nothing. Check the WHERE
          clause, or run it without one.
        </p>
      </div>
    );
  }
  return (
    <>
      <div className="res-meta">
        <span className="rm-l">
          <b className="num">
            {formatCount(rows.length)} {rows.length === 1 ? "row" : "rows"}
          </b>
          {ms !== undefined && (
            <>
              {" · "}
              <span className="num">{ms} ms</span>
            </>
          )}
          {" · "}
          <span
            className="ro-tip"
            // biome-ignore lint/a11y/noNoninteractiveTabindex: a keyboard user reaches the tip
            tabIndex={0}
            title="Query results can't be edited inline. To change data, use the Tables page or run an UPDATE or INSERT statement in SQL."
          >
            not editable
          </span>
          {part.truncated && <Tag>truncated at {formatCount(MAX_ROWS)} rows</Tag>}
        </span>
        <span className="rm-r">
          <Btn
            size="sm"
            icon={<IconDownload {...ico} />}
            onClick={() => downloadCsv(`${name}.csv`, toCsv(columns, rows))}
          >
            Export CSV
          </Btn>
        </span>
      </div>
      <div className="res-grid">
        <GridSheet label={label} columns={columns} rows={rows} readOnly />
      </div>
    </>
  );
}

function ErrorView({ r, wrote, label }: { r: DbResultBody; wrote: boolean; label?: string }) {
  const err = r.error;
  if (!err) return null;
  const refused = !wrote && READ_REFUSED.has(err.sqlstate);
  return (
    <div className="card errp" role="alert">
      <div className="errh">
        <span className="st failed only">
          <i aria-hidden="true" />
        </span>
        <b>ERROR</b>
        <span className="mono sm">{err.sqlstate}</span>
        {err.position ? <span className="mono sm end">at character {err.position}</span> : null}
      </div>
      <div className="errb">
        {label && <div className="sm">{label}</div>}
        <div className="faint sm">
          {refused ? "Refused in read mode." : "The database refused that statement."}
        </div>
        {/* The message is user data inside the encrypted body; shown as text only. */}
        <div className="errm">{err.message}</div>
        {refused && (
          <div className="sm">
            An admin can turn on <b>Allow writes</b> for this page and run it again.
          </div>
        )}
        {r.applied === "none" && wrote && (
          <div className="sm">
            <b>Nothing was applied.</b> The whole run was rolled back.
          </div>
        )}
        {r.applied === "maybe" && (
          <div className="sm">
            <b>Check the data.</b> Changes made before this point may have been applied.
          </div>
        )}
        {r.applied !== "maybe" && !(r.applied === "none" && wrote) && (
          <div className="sm">Nothing was changed.</div>
        )}
      </div>
    </div>
  );
}

export function ResultView({ state, wrote }: { state: RunState; wrote: boolean }) {
  if (state.phase === "idle") {
    return (
      <p className="muted sm">
        <IconInfoCircle {...ico} /> Run a statement to see its result here.
      </p>
    );
  }
  if (state.phase === "running") return <p className="muted sm">Running…</p>;
  if (state.phase === "failed") {
    return (
      <Banner tone="bad" icon={<IconCircleX {...ico} />}>
        <b>
          {wrote && ["write_unknown", "interrupted"].includes(failureCode(state.error))
            ? "Check the data."
            : "That didn't run."}
        </b>{" "}
        {dbErrorMessage(state.error)}
      </Banner>
    );
  }
  const r: DbResultBody = state.result;
  const statements = r.statements;
  if (statements && statements.length > 0) {
    const total = statements.length;
    const failedAt = r.error ? (r.failed_statement ?? total) : total;
    const shown = statements.slice(0, failedAt);
    const rolledBack = r.applied === "none" && wrote;
    return (
      <div className="res-stack">
        {shown.map((s, i) => {
          const label = `Statement ${i + 1}`;
          return (
            // The statements have no identity but their position.
            // biome-ignore lint/suspicious/noArrayIndexKey: ordered, never reordered
            <section key={i} aria-label={label} className={cx(rolledBack && "rolled")}>
              <div className="res-head">
                <b>{label}</b>
                <span className="muted mono">
                  {(s.columns?.length ?? 0) > 0 ? (s.command ?? "") : ""}
                </span>
                {rolledBack && <Tag>rolled back</Tag>}
              </div>
              <PartView
                part={s}
                label={`Result of ${label.toLowerCase()}`}
                name={`result-${i + 1}`}
              />
            </section>
          );
        })}
        {r.error ? (
          <ErrorView r={r} wrote={wrote} label={`Statement ${failedAt + 1} failed`} />
        ) : (
          <div className="sm muted mono">
            {formatCount(total)} statements · {r.ms} ms
          </div>
        )}
      </div>
    );
  }
  if (r.error) return <ErrorView r={r} wrote={wrote} />;
  return <PartView part={r} label="Result" ms={r.ms} name="result" />;
}

function HelpView() {
  return (
    <div className="card pad help">
      <b>Built-in lookups</b>
      <span className="muted sm">
        These are not psql. They run fixed read-only queries, one command per run.
      </span>
      {META_HELP.map((h) => (
        <div key={h.cmd} className="row">
          <code className="mono help-cmd">{h.cmd}</code>
          <span className="sm">{h.text}</span>
        </div>
      ))}
    </div>
  );
}

type WritePlan = Extract<RunPlan, { kind: "write" }>;

export function DatabaseConsole({
  slug,
  db,
  canWrite,
  guard,
}: {
  slug: string;
  db: string;
  canWrite: boolean;
  guard: boolean;
}) {
  const run = useDbRun(slug, db);
  const [sql, setSql] = useState("");
  const [writes, setWrites] = useState(false);
  const [wrote, setWrote] = useState(false);
  const [note, setNote] = useState<string | null>(null);
  const [help, setHelp] = useState(false);
  const [selected, setSelected] = useState(false);
  // The plan, with the exact text, captured when Run was pressed. The dialog and
  // the request both use this, never what the editor holds by then.
  const [pending, setPending] = useState<WritePlan | null>(null);
  const editor = useRef<HTMLTextAreaElement | null>(null);

  // "Open in console" on the Tables page leaves a SELECT in sessionStorage. Take it once, when
  // the page mounts, and put it in the editor. It is only text: nothing runs until the person
  // presses Run. The ref keeps React's development double-mount from taking it twice.
  const handoff = useRef(false);
  useEffect(() => {
    if (handoff.current) return;
    handoff.current = true;
    const text = takeConsoleSql();
    if (text) setSql(text);
  }, []);

  const writesOn = writes && canWrite && !guard;
  const busy = run.state.phase === "running";

  const onSelection = (start: number, end: number) =>
    setSelected(sql.slice(Math.min(start, end), Math.max(start, end)).trim() !== "");

  const send = (plan: WritePlan, typedName: string | undefined) => {
    setWrote(true);
    void run.run("write", {
      op: "pg.exec",
      sql: plan.sql,
      confirm: plan.needsName ? "typed" : "simple",
      ...(plan.needsName ? { typedName } : {}),
    });
  };

  const submit = () => {
    setNote(null);
    const el = editor.current;
    const text = captureRun(sql, el?.selectionStart ?? 0, el?.selectionEnd ?? 0);
    const plan = planRun(text, writesOn);
    switch (plan.kind) {
      case "empty":
        return;
      case "help":
        setHelp(true);
        return;
      case "note":
        setHelp(false);
        setNote(plan.message);
        return;
      case "read":
        setHelp(false);
        setWrote(false);
        void run.run("read", {
          op: "pg.query",
          sql: plan.sql,
          ...(plan.params.length > 0 ? { params: plan.params } : {}),
          maxRows: MAX_ROWS,
        });
        return;
      case "write":
        setHelp(false);
        // Only a statement that needs the database name opens a dialog.
        if (plan.needsName) setPending(plan);
        else send(plan, undefined);
    }
  };

  const doWrite = (typedName: string | undefined) => {
    if (!pending) return;
    const plan = pending;
    setPending(null);
    send(plan, typedName);
  };

  const turnOff = () => setWrites(false);

  // A cancelled read just ends. A cancelled write may already have run.
  const cancel = () => {
    run.cancel();
    if (wrote) {
      setNote(
        "You cancelled a change. It may have been applied: check the data before running it again.",
      );
    }
  };

  return (
    <div className="console">
      <PageHeader
        label={`${db} · console`}
        title="Console"
        acts={
          <>
            <span className={cx("chip", writesOn && "on")}>
              {writesOn ? "read / write" : "read only"}
            </span>
            <span className="chip">timeout 60 s</span>
            <WriteToggle on={writes} onChange={setWrites} allowed={canWrite} guard={guard} />
          </>
        }
      />
      {writesOn ? (
        <WritesOnBanner
          onTurnOff={turnOff}
          what="Changes run at once, except the ones that can destroy data: those ask for the database name first."
        />
      ) : guard ? (
        <Banner tone="bad">
          <b>Writes are blocked.</b> This database is at 120% of its quota. Free space or raise the
          quota first. (Soft guard: a session can switch it off.)
        </Banner>
      ) : (
        <Banner icon={<IconShieldCheck {...ico} />} tone="info">
          <b>Read mode.</b> Statements that change data are refused. It does not show rows hidden by
          row-level security.
          {!canWrite && " Writing needs the admin role."}
        </Banner>
      )}
      <SqlEditor
        value={sql}
        onChange={setSql}
        onRun={submit}
        disabled={busy}
        inputRef={editor}
        onSelectionChange={onSelection}
      />
      <div className="edbar">
        <span className="sm lockline">
          <IconLock {...ico} /> Every run is audited, without the SQL.
        </span>
        <span className="runbar">
          <span className="kbd">Ctrl Enter</span>
          <Btn
            kind="primary"
            icon={<IconPlayerPlay {...ico} />}
            loading={busy}
            disabled={sql.trim() === ""}
            onClick={submit}
          >
            {selected ? "Run selection" : "Run"}
          </Btn>
          <Btn icon={<IconPlayerStop {...ico} />} disabled={!busy} onClick={cancel}>
            Cancel
          </Btn>
        </span>
      </div>
      <p className="muted sm console-note">
        60 s limit · {formatCount(MAX_ROWS)} rows at most. Separate statements with{" "}
        <code className="mono">;</code> (up to 50). Select text to run only that. Type{" "}
        <code className="mono">\?</code> for the built-in lookups such as{" "}
        <code className="mono">\dt</code>.
        {writesOn && " With writes on, all changes run as one all-or-nothing transaction."}
      </p>
      {note && (
        <p className="sm note-bad" role="alert">
          {note}
        </p>
      )}
      <div id="result" aria-live="polite">
        {help ? <HelpView /> : <ResultView state={run.state} wrote={wrote} />}
      </div>
      <ConfirmWrite
        open={pending !== null}
        onOpenChange={(o) => !o && setPending(null)}
        title={pending?.removes ? "This run destroys data" : "Confirm this change"}
        description={
          pending?.removes ? (
            <>
              <b className="mono">{pending.keyword}</b> can remove data for good. Type the database
              name to confirm.
            </>
          ) : (
            <>
              {pending && pending.count > 1 ? `${pending.count} statements, including ` : ""}
              <b className="mono">{pending?.keyword}</b> changes <b>{db}</b>. Type the database name
              to confirm.
            </>
          )
        }
        preview={
          // The statement is the user's own text, shown as text.
          <pre className="sqlprev">
            {pending && pending.sql.length > 600 ? `${pending.sql.slice(0, 600)}…` : pending?.sql}
          </pre>
        }
        destructive
        dbName={db}
        actionLabel={pending && pending.count > 1 ? "Run all statements" : "Run statement"}
        onConfirm={doWrite}
      />
    </div>
  );
}
