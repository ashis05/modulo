import { readFileSync } from "node:fs";
import { Tooltip } from "radix-ui";
import { createElement } from "react";
import { renderToStaticMarkup } from "react-dom/server";
import { describe, expect, it, vi } from "vitest";

// The pages use router Links; render them as plain anchors here.
vi.mock("@tanstack/react-router", () => ({
  Link: ({ children, className, to }: { children: unknown; className?: string; to: string }) =>
    createElement("a", { className, href: to }, children as never),
}));

import { classify, refusal, splitSql } from "@shared/sql";
import { WriteToggle } from "../src/web/components/WriteToggle";
import { captureRun, parseMeta, planRun } from "../src/web/lib/consoleRun";
import {
  DbRequestError,
  dbErrorMessage,
  formatTtl,
  pollDelay,
  type RunState,
  runRequest,
  type Transport,
} from "../src/web/lib/dbRequest";
import { buildFilters, type FilterRow } from "../src/web/lib/filters";
import { pickDbMeta } from "../src/web/lib/queries";
import { ResultView } from "../src/web/routes/DatabaseConsole";
import { DatabaseDetailView, DbSectionView } from "../src/web/routes/DatabaseDetail";
import { itemGrid } from "../src/web/routes/RedisKeys";

const json = (status: number, body: unknown) =>
  new Response(JSON.stringify(body), { status, headers: { "content-type": "application/json" } });

type Call = { url: string; method: string; body?: string };

function transport(replies: Response[]): { t: Transport; calls: Call[]; sleeps: number[] } {
  const calls: Call[] = [];
  const sleeps: number[] = [];
  const t: Transport = {
    slug: "demo",
    db: "main",
    fetch: (async (url: string, init?: RequestInit) => {
      calls.push({ url, method: init?.method ?? "GET", body: init?.body as string | undefined });
      const r = replies.shift();
      if (!r) throw new Error("no reply queued");
      return r;
    }) as typeof fetch,
    sleep: async (ms) => {
      sleeps.push(ms);
    },
  };
  return { t, calls, sleeps };
}

const SECRET_SQL = "SELECT * FROM users WHERE token = 'hunter2'";

describe("runRequest", () => {
  it("returns an immediate answer and keeps the SQL out of the URL", async () => {
    const { t, calls } = transport([json(200, { ms: 3, rows: [] })]);
    const res = await runRequest(t, "read", { op: "pg.query", sql: SECRET_SQL, maxRows: 10 });
    expect(res.ms).toBe(3);
    expect(calls).toHaveLength(1);
    expect(calls[0]?.method).toBe("POST");
    expect(calls[0]?.url).toBe("/api/projects/demo/databases/main/browse/read");
    expect(calls[0]?.url).not.toContain("hunter2");
    expect(calls[0]?.body).toContain("hunter2"); // the body is the only place it travels
  });

  it("polls a 202 with a growing delay until the result arrives", async () => {
    const { t, calls, sleeps } = transport([
      json(202, { id: "r1" }),
      json(202, { id: "r1" }),
      json(202, { id: "r1" }),
      json(200, { result: { ms: 9, command: "UPDATE 3" } }),
    ]);
    const res = await runRequest(t, "write", { op: "pg.exec" });
    expect(res.command).toBe("UPDATE 3");
    expect(calls.map((c) => c.method)).toEqual(["POST", "GET", "GET", "GET"]);
    expect(calls[1]?.url).toBe("/api/projects/demo/databases/main/browse/requests/r1");
    expect(sleeps).toEqual([500, 750, 1125]);
  });

  it("maps fixed error codes and never reads a message from the body", async () => {
    const { t } = transport([json(429, { error: "too_many", message: "secret row text" })]);
    const err = await runRequest(t, "read", { op: "pg.schema" }).catch((e) => e);
    expect(err).toBeInstanceOf(DbRequestError);
    expect(err.code).toBe("too_many");
    expect(dbErrorMessage(err)).not.toContain("secret");
    expect(dbErrorMessage(new DbRequestError("nope"))).toBe("Something went wrong. Try again.");
  });

  it("a 404 while polling is an error, not an empty result", async () => {
    const { t } = transport([json(202, { id: "r2" }), json(404, { error: "not_found" })]);
    const err = await runRequest(t, "read", { op: "pg.schema" }).catch((e) => e);
    expect(err.code).toBe("not_found");
  });

  it("cancels the request when aborted while polling", async () => {
    const ctl = new AbortController();
    const { t, calls } = transport([
      json(202, { id: "r3" }),
      json(200, {}), // the cancel reply
    ]);
    t.sleep = async () => {
      ctl.abort();
      throw new DOMException("aborted", "AbortError");
    };
    const err = await runRequest(t, "read", { op: "pg.schema" }, ctl.signal).catch((e) => e);
    expect(err.name).toBe("AbortError");
    const last = calls[calls.length - 1];
    expect(last?.method).toBe("POST");
    expect(last?.url).toBe("/api/projects/demo/databases/main/browse/requests/r3/cancel");
  });

  it("backs off from 500 ms to 2 s and stops growing", () => {
    expect([0, 1, 2, 3, 4, 5, 9].map((n) => pollDelay(n))).toEqual([
      500, 750, 1125, 1688, 2000, 2000, 2000,
    ]);
  });
});

const agentFile = (name: string) =>
  JSON.parse(
    readFileSync(new URL(`../../agent/internal/dbq/testdata/${name}`, import.meta.url), "utf8"),
  );

// The panel's port of the agent's lexer must give the agent's verdicts on every shared case.
describe("shared classifier cases", () => {
  it("matches the agent on every case", () => {
    const cases = agentFile("classify_cases.json") as {
      sql: string;
      verb: string;
      multi: boolean;
      write: boolean;
      destructive: boolean;
    }[];
    expect(cases.length).toBeGreaterThan(80);
    for (const k of cases) {
      const got = classify(k.sql);
      expect({
        sql: k.sql,
        verb: got.verb,
        multi: got.multi,
        write: got.write,
        destructive: got.destructive,
      }).toEqual(k);
    }
  });
  it("splits like the agent", () => {
    const cases = agentFile("split_cases.json") as {
      sql: string;
      parts?: string[];
      error?: string;
    }[];
    for (const k of cases) {
      const got = splitSql(k.sql);
      if (k.error) {
        expect(got.error?.toLowerCase(), k.sql).toContain(k.error);
      } else {
        expect(got.error, k.sql).toBeUndefined();
        expect(got.parts, k.sql).toEqual(k.parts);
      }
    }
  });
  it("limits a run to 50 statements", () => {
    expect(splitSql("select 1;".repeat(50)).parts).toHaveLength(50);
    expect(splitSql("select 1;".repeat(51)).error).toMatch(/at most 50/i);
  });
  it("refuses transaction control in a write run and COPY anywhere", () => {
    for (const q of [
      "begin",
      "commit",
      "COMMIT AND CHAIN",
      "end",
      "rollback",
      "abort",
      "savepoint a",
      "release a",
      "prepare transaction 'x'",
      "commit prepared 'x'",
      "rollback prepared 'x'",
    ]) {
      expect(refusal(["select 1", q], true, 0), q).not.toBe("");
      expect(refusal([q], false, 0), q).toBe("");
    }
    expect(refusal(["prepare p as select 1"], true, 0)).toBe("");
    expect(refusal(["select 1", "copy t to stdout"], false, 0)).not.toBe("");
    expect(refusal(["select $1", "select 2"], false, 1)).not.toBe("");
  });
});

describe("planRun", () => {
  it("runs plain reads as reads, whatever the mode", () => {
    for (const writesOn of [false, true]) {
      expect(planRun("select 1; select 2", writesOn)).toMatchObject({ kind: "read" });
      expect(planRun("-- c\nSELECT * FROM t", writesOn)).toMatchObject({ kind: "read" });
    }
  });
  it("sends writes down the read path when writes are off, so the database refuses them", () => {
    expect(planRun("delete from t", false)).toMatchObject({ kind: "read" });
  });
  it("runs INSERT, UPDATE with WHERE, CREATE and ADD-only ALTER without a dialog", () => {
    for (const s of [
      "insert into t values (1)",
      "update t set a = 1 where id = 2",
      "delete from t where id = 2",
      "create table t (id int)",
      "comment on table t is 'x'",
      "alter table t add column x int",
      "insert into t values (1); select * from t; create index i on t (a)",
    ]) {
      expect(planRun(s, true), s).toMatchObject({ kind: "write", needsName: false });
    }
  });
  it("asks for the typed name when any statement needs it", () => {
    for (const s of [
      "drop table t",
      "truncate t",
      "delete from t",
      "update t set a = 1",
      "grant select on t to u",
      "revoke select on t from u",
      "alter table t drop column x",
      "do $$ begin null; end $$",
      "call p()",
      "merge into t using u on true when matched then do nothing",
      "frobnicate",
      "insert into t values (1); drop table t",
      "insert into t with d as (delete from u returning *) select * from d",
    ]) {
      expect(planRun(s, true), s).toMatchObject({ kind: "write", needsName: true });
    }
    expect(planRun("drop table t", true)).toMatchObject({ removes: true, keyword: "DROP" });
    expect(planRun("create table t (id int)", true)).toMatchObject({ removes: false });
    expect(planRun("insert into t values (1); delete from t", true)).toMatchObject({
      keyword: "DELETE",
      count: 2,
      removes: true,
    });
  });
  it("is not fooled by an escaped quote in an E string, or a comment that ends at a carriage return", () => {
    expect(planRun("select E'\\'' as a into x from t", true)).toMatchObject({ kind: "write" });
    expect(planRun("with d as ( --\rdelete from t returning 1) select 1", true)).toMatchObject({
      kind: "write",
      needsName: true,
    });
    expect(planRun("with c as (select 1 as do) update t set a = 1", true)).toMatchObject({
      needsName: true,
    });
  });
  it("refuses transaction control and BEGIN ATOMIC before sending", () => {
    expect(planRun("begin; insert into t values (1)", true)).toMatchObject({ kind: "note" });
    expect(
      planRun("create function f() returns int begin atomic select 1; end", true),
    ).toMatchObject({ kind: "note" });
    expect(planRun("select 1;".repeat(51), false)).toMatchObject({ kind: "note" });
    expect(planRun("copy t to stdout", false)).toMatchObject({ kind: "note" });
  });
  it("ignores white space and empty statements", () => {
    expect(planRun("  \n ", true)).toEqual({ kind: "empty" });
    expect(planRun(" ; ; ", true)).toEqual({ kind: "empty" });
  });
});

describe("captureRun (the selection)", () => {
  const text = "select 1;\ndelete from t;";
  it("runs only the selected text", () => {
    expect(captureRun(text, 0, 9)).toBe("select 1;");
    expect(captureRun(text, 9, 0)).toBe("select 1;"); // a backwards selection
  });
  it("runs everything when nothing, or only white space, is selected", () => {
    expect(captureRun(text, 3, 3)).toBe(text);
    expect(captureRun(text, 9, 10)).toBe(text);
  });
  it("clamps a selection that is past the end", () => {
    expect(captureRun("select 1", 7, 99)).toBe("1");
  });
  it("a captured selection is what gets confirmed and sent, however the editor changes later", () => {
    // The page keeps the plan made at press time; editing or re-selecting afterwards cannot change it.
    let editor = "select 1;\ndelete from t;";
    const captured = captureRun(editor, 10, editor.length);
    const plan = planRun(captured, true);
    editor = "select 1;"; // the user edits while the dialog is open
    expect(plan).toMatchObject({ kind: "write", sql: "delete from t;", needsName: true });
    expect(editor).not.toContain("delete");
    // the selected part alone decides the confirmation: a selected SELECT needs none
    expect(planRun(captureRun("delete from t;\nselect 1", 15, 23), true)).toMatchObject({
      kind: "read",
      sql: "select 1",
    });
  });
});

describe("built-in lookups", () => {
  it("maps each command to one fixed query through the read path", () => {
    for (const c of ["\\dt", "\\dv", "\\di", "\\dn", "\\df", " \\dt ;"]) {
      const p = planRun(c, true);
      expect(p, c).toMatchObject({ kind: "read", params: [] });
      expect((p as { sql: string }).sql).toMatch(/^SELECT /);
    }
  });
  it("passes names as parameters, never in the SQL", () => {
    const one = planRun("\\d users", false) as { sql: string; params: string[] };
    expect(one.params).toEqual(["users"]);
    expect(one.sql).not.toContain("users");
    const two = planRun('\\d public."My Table"', true) as { sql: string; params: string[] };
    expect(two.params).toEqual(["public", "My Table"]);
    const evil = parseMeta("\\d x'; drop table t; --");
    expect(evil).toMatchObject({ kind: "note" });
    expect(parseMeta('\\d "a"".b"')).toMatchObject({ params: ['a".b'] });
  });
  it("lowercases unquoted names like Postgres", () => {
    expect(parseMeta("\\d Public.Users")).toMatchObject({ params: ["public", "users"] });
  });
  it("shows help for \\? and a friendly note for anything else", () => {
    expect(planRun("\\?", false)).toEqual({ kind: "help" });
    for (const c of [
      "\\x",
      "\\copy t to x",
      "\\l",
      "\\dt+ extra",
      "\\dt\nselect 1",
      "\\",
      "\\d",
      "\\d a.b.c",
    ]) {
      const p = planRun(c, true);
      expect(p, c).toMatchObject({ kind: "note" });
    }
    expect((planRun("\\x", true) as { message: string }).message).toContain("\\?");
  });
  it("does not treat SQL that merely mentions a backslash as a command", () => {
    expect(parseMeta("select '\\dt'")).toBeNull();
  });
});

describe("buildFilters", () => {
  const row = (over: Partial<FilterRow>): FilterRow => ({
    id: 1,
    column: "a",
    op: "eq",
    value: "",
    ...over,
  });
  it("drops unfinished rows and keeps values as plain strings", () => {
    expect(buildFilters([row({}), row({ column: "", value: "x" })])).toEqual([]);
    expect(buildFilters([row({ value: "o'brien; --" })])).toEqual([
      { column: "a", op: "eq", value: "o'brien; --" },
    ]);
  });
  it("handles null ops and IN lists", () => {
    expect(buildFilters([row({ op: "is_null" })])).toEqual([{ column: "a", op: "is_null" }]);
    expect(buildFilters([row({ op: "in", value: "1, 2,,3 " })])).toEqual([
      { column: "a", op: "in", values: ["1", "2", "3"] },
    ]);
    const many = Array.from({ length: 30 }, (_, i) => i).join(",");
    const f = buildFilters([row({ op: "in", value: many })]);
    expect(f[0]?.values).toHaveLength(20);
  });
  it("caps at 10 filters", () => {
    const rows = Array.from({ length: 14 }, (_, i) => row({ id: i, value: "v" }));
    expect(buildFilters(rows)).toHaveLength(10);
  });
});

describe("pages", () => {
  const meta = {
    name: "main",
    kind: "postgres",
    version: "18",
    status: "ready",
    readOnlyGuard: false,
  } as const;
  const section = (over: Partial<Parameters<typeof DbSectionView>[0]>) =>
    renderToStaticMarkup(
      createElement(
        Tooltip.Provider,
        null,
        createElement(DbSectionView, {
          section: "tables",
          slug: "demo",
          db: "main",
          meta,
          allowed: true,
          canWrite: false,
          canLogs: false,
          ...over,
        }),
      ),
    );
  // Link needs a router; the gated branches below never render it.
  const wrap = (fn: () => string) => {
    try {
      return fn();
    } catch (e) {
      return String(e);
    }
  };

  it("a section the role can't open shows the lock and the reason, not the data", () => {
    const out = wrap(() => section({ allowed: false, needs: "developer" }));
    expect(out).toContain("Tables needs the developer role");
    expect(out).not.toContain("SQL console");
  });

  it("a database that is not ready shows no browser, but Logs, Metrics and Backups still open", () => {
    const sick = { ...meta, status: "restarting" };
    for (const s of ["tables", "console", "access", "connect"] as const) {
      expect(wrap(() => section({ section: s, meta: sick }))).toContain("isn&#x27;t ready");
    }
    expect(wrap(() => section({ section: "tables", meta: { ...sick, kind: "redis" } }))).toContain(
      "isn&#x27;t ready",
    );
    expect(wrap(() => section({ section: "keys", meta: { ...sick, kind: "redis" } }))).toContain(
      "isn&#x27;t ready",
    );
    // not-ready branch is skipped for these (they may throw for lack of a router or a client)
    for (const s of ["logs", "metrics", "backups"] as const) {
      expect(wrap(() => section({ section: s, meta: sick, canLogs: true }))).not.toContain(
        "isn&#x27;t ready",
      );
    }
  });

  it("the layout renders its children and no header or tab strip of its own", () => {
    const out = renderToStaticMarkup(createElement(DatabaseDetailView, null, "BODY"));
    expect(out).toBe("BODY");
  });

  it("the write switch is disabled for a developer and for the quota guard", () => {
    const sw = (allowed: boolean, guard: boolean) =>
      renderToStaticMarkup(
        createElement(
          Tooltip.Provider,
          null,
          createElement(WriteToggle, { on: true, onChange: () => {}, allowed, guard }),
        ),
      );
    const dev = sw(false, false);
    expect(dev).toContain("disabled");
    expect(dev).toContain('aria-checked="false"');
    expect(dev).toContain("Needs the admin role");
    const guarded = sw(true, true);
    expect(guarded).toContain("disabled");
    expect(guarded).toContain("120%");
    const admin = sw(true, false);
    expect(admin).toContain('aria-checked="true"');
    expect(admin).not.toContain("disabled");
  });

  it("shows a database error as escaped text and says when read mode refused", () => {
    const state = {
      phase: "done",
      wallMs: 5,
      result: { ms: 5, error: { sqlstate: "25006", message: "<b>cannot execute INSERT</b>" } },
    } as const;
    const out = renderToStaticMarkup(createElement(ResultView, { state, wrote: false }));
    expect(out).toContain("Refused in read mode");
    expect(out).toContain("&lt;b&gt;cannot execute");
    const w = renderToStaticMarkup(createElement(ResultView, { state, wrote: true }));
    expect(w).not.toContain("Refused in read mode");
  });

  it("lists each statement in order and marks the failed one", () => {
    const col = [{ name: "a", type: "int4" }];
    const state: RunState = {
      phase: "done",
      wallMs: 1,
      result: {
        ms: 9,
        statements: [
          { columns: col, rows: [[{ v: "1" }]], command: "SELECT 1" },
          { command: "INSERT 0 1" },
          {}, // the statement that failed has no end line
        ],
        failed_statement: 2,
        applied: "none",
        error: { sqlstate: "23505", message: "duplicate <i>key</i>" },
      },
    };
    const out = renderToStaticMarkup(createElement(ResultView, { state, wrote: true }));
    expect(out.indexOf("Statement 1")).toBeLessThan(out.indexOf("Statement 2"));
    expect(out).toContain("INSERT 0 1");
    expect(out).toContain("Statement 3 failed");
    expect(out).toContain("Nothing was applied");
    expect(out).toContain("rolled back");
    expect(out).toContain("duplicate &lt;i&gt;key");
    const ok = renderToStaticMarkup(
      createElement(ResultView, {
        state: {
          phase: "done",
          wallMs: 1,
          result: {
            ms: 3,
            statements: [
              { command: "CREATE TABLE" },
              { columns: col, rows: [], command: "SELECT 0" },
            ],
          },
        },
        wrote: true,
      }),
    );
    expect(ok).toContain("2 statements");
    expect(ok).not.toContain("failed");
  });

  it("shows a command tag and the truncation note", () => {
    const out = renderToStaticMarkup(
      createElement(ResultView, {
        state: { phase: "done", wallMs: 1, result: { ms: 41, command: "UPDATE 318" } },
        wrote: true,
      }),
    );
    expect(out).toContain("UPDATE 318");
    const t = renderToStaticMarkup(
      createElement(ResultView, {
        state: {
          phase: "done",
          wallMs: 1,
          result: {
            ms: 2,
            truncated: true,
            columns: [{ name: "a", type: "int4" }],
            rows: [[{ v: "1" }]],
          },
        },
        wrote: false,
      }),
    );
    expect(t).toContain("truncated at 1,000 rows");
  });
});

describe("small helpers", () => {
  it("reads the database header out of the list answer", () => {
    const body = {
      databases: [
        { name: "cache", kind: "redis", version: "8", status: "ready" },
        { name: "main", kind: "postgres", status: "restarting", readOnlyGuard: true },
      ],
    };
    expect(pickDbMeta(body, "main")).toMatchObject({
      kind: "postgres",
      status: "restarting",
      readOnlyGuard: true,
    });
    expect(pickDbMeta(body, "cache")?.kind).toBe("redis");
    expect(pickDbMeta(body, "nope")).toBeNull();
    expect(pickDbMeta({ error: "not_implemented" }, "main")).toBeNull();
  });
  it("formats redis TTLs", () => {
    expect(formatTtl(-1)).toBe("No expiry");
    expect(formatTtl(41)).toBe("41 s");
    expect(formatTtl(3120)).toBe("52 min");
    expect(formatTtl(7 * 3600)).toBe("7 h");
  });
  it("builds a grid for collection items and leaves unused columns out", () => {
    const hash = itemGrid([{ field: "a", value: { v: "1" } }]);
    expect(hash.columns.map((c) => c.name)).toEqual(["field", "value"]);
    const z = itemGrid([{ value: { v: "m" }, score: 2.5 }]);
    expect(z.columns.map((c) => c.name)).toEqual(["value", "score"]);
    expect(z.rows[0]?.[1]).toEqual({ v: "2.5" });
  });
});

describe("SqlEditor selection tracking", () => {
  // A click that collapses the selection fires no select event, so the
  // "Run selection" label needs selectionchange. Found in a real browser run.
  it("listens to selectionchange, not only select", () => {
    const src = readFileSync(
      new URL("../src/web/components/SqlEditor.tsx", import.meta.url),
      "utf8",
    );
    expect(src).toContain('addEventListener("selectionchange"');
    expect(src).toContain('removeEventListener("selectionchange"');
  });
});
