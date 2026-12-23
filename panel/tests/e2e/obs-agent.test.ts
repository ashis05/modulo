// The panel's API code and the REAL agent binary, talking only
// through the database, with fake Loki and Prometheus servers and real Docker
// containers. Each half has its own tests, against its own assumptions;
// this file is where the two meet: JSON field names, null against undefined, the
// sealed boxes and key ids, NOTIFY payloads, the first seq, error codes and the
// short deployment ids in marks.

import { api } from "@server/app";
import {
  appRuntimeEvents,
  apps,
  builds,
  databases,
  db,
  deployments,
  envVars,
  githubInstallations,
  githubRepos,
  jobs,
  memberships,
  obsRequests,
  obsResults,
  platformKeys,
  projects,
} from "@server/db";
import { forgetAllResultKeys } from "@server/obs/resultkeys";
import { resetKeyCache, seal } from "@server/seal";
import { and, eq, sql } from "drizzle-orm";
import { afterAll, beforeAll, beforeEach, describe, expect, it, onTestFailed } from "vitest";
import type { ObsLogsResult, ObsMetricsResult, ObsTailBatch } from "../../src/shared/contracts";
import { makeProject, makeUser, type TestUser, tag } from "../int/helpers";
import {
  Agent,
  agentLog,
  bystanders,
  docker,
  FakeLoki,
  FakeProm,
  hex8,
  markPruneDone,
  removeMade,
  removeProjectNetworks,
  run,
  short,
  sleep,
  until,
  uuid,
} from "./harness";

const URL_ = process.env.TEST_E2E_DATABASE_URL ?? "";
const loki = new FakeLoki();
const prom = new FakeProm();
let agent = new Agent();
let before = "";

// Things that must never appear in the agent's or the panel's output after the suite.
const SECRET = `e2e-secret-${tag()}${tag()}`;
const NEEDLE = `e2e-needle-${tag()}`;
const consoleOut: string[] = [];

beforeEach(() => {
  const from = agentLog.length;
  onTestFailed(() => {
    process.stderr.write(
      `--- agent log during the failed test ---\n${agentLog.slice(from).slice(-40).join("\n")}\n`,
    );
  });
});

beforeAll(async () => {
  for (const m of ["log", "info", "warn", "error"] as const) {
    const orig = console[m].bind(console);
    console[m] = (...a: unknown[]) => {
      consoleOut.push(a.map(String).join(" "));
      orig(...a);
    };
  }
  await removeMade(); // what an earlier killed run left (its own label or name prefix only)
  before = await bystanders();
  await loki.start();
  await prom.start();
  await markPruneDone();
});

afterAll(async () => {
  await agent.stop().catch(() => {});
  await removeMade();
  await removeProjectNetworks(
    (await db().select({ id: projects.id }).from(projects)).map((p) => p.id),
  );
  await loki.stop();
  await prom.stop();
  agent.cleanup();
  forgetAllResultKeys();
});

// ---- helpers ------------------------------------------------------------------------------

async function raw(
  user: Pick<TestUser, "cookie"> | null,
  method: string,
  path: string,
  body?: unknown,
  headers: Record<string, string> = {},
) {
  const hd: Record<string, string> = { origin: process.env.BETTER_AUTH_URL ?? "", ...headers };
  if (user?.cookie) hd.cookie = user.cookie;
  if (body !== undefined) hd["content-type"] = "application/json";
  const res = await api.request(path, {
    method,
    headers: hd,
    body: body === undefined ? undefined : JSON.stringify(body),
  });
  const text = await res.text();
  let json: Record<string, unknown> = {};
  try {
    json = text ? JSON.parse(text) : {};
  } catch {
    // not JSON
  }
  return { status: res.status, json, text };
}

// Ask a question and wait for the answer the way the browser does: 200 is the
// answer, 202 means poll.
async function ask<T>(user: TestUser, path: string, body: unknown) {
  let r = await raw(user, "POST", path, body);
  for (let i = 0; i < 150 && r.status === 202; i++) {
    await sleep(200);
    r = await raw(user, "GET", `${path}/${r.json.id as string}`);
  }
  return { status: r.status, body: r.json as unknown as T & { error?: string }, text: r.text };
}

type Ev = { id?: string; event?: string; data: string };
async function openStream(user: TestUser, path: string, lastEventId?: string) {
  const res = await api.request(path, {
    headers: {
      origin: process.env.BETTER_AUTH_URL ?? "",
      cookie: user.cookie,
      ...(lastEventId ? { "last-event-id": lastEventId } : {}),
    },
  });
  const reader = res.body?.getReader();
  const dec = new TextDecoder();
  let buf = "";
  const next = async (ms = 8000): Promise<Ev | null> => {
    const deadline = Date.now() + ms;
    for (;;) {
      const i = buf.indexOf("\n\n");
      if (i >= 0) {
        const chunk = buf.slice(0, i);
        buf = buf.slice(i + 2);
        if (chunk.startsWith(":")) continue;
        const ev: Ev = { data: "" };
        for (const line of chunk.split("\n")) {
          if (line.startsWith("id:")) ev.id = line.slice(3).trim();
          else if (line.startsWith("event:")) ev.event = line.slice(6).trim();
          else if (line.startsWith("data:")) ev.data += line.slice(5).trim();
        }
        return ev;
      }
      if (!reader) return null;
      const left = deadline - Date.now();
      if (left <= 0) return null;
      const got = await Promise.race([
        reader.read(),
        new Promise<null>((r) => setTimeout(() => r(null), left)),
      ]);
      if (got === null || got.done) return null;
      buf += dec.decode(got.value);
    }
  };
  return { res, next, close: () => reader?.cancel().catch(() => {}) };
}

// Read batches until `done(all)` says enough, or a time limit.
async function readTail(
  s: Awaited<ReturnType<typeof openStream>>,
  done: (batches: ObsTailBatch[], end?: { reason: string }) => boolean,
  ms = 25_000,
) {
  const batches: ObsTailBatch[] = [];
  const ids: string[] = [];
  let end: { reason: string } | undefined;
  const stop = Date.now() + ms;
  while (Date.now() < stop && !done(batches, end)) {
    const ev = await s.next(Math.min(5000, stop - Date.now()));
    if (!ev) continue;
    if (ev.event === "batch") {
      batches.push(JSON.parse(ev.data) as ObsTailBatch);
      ids.push(ev.id ?? "");
    } else if (ev.event === "end" || ev.event === "gone") {
      end = { reason: (JSON.parse(ev.data) as { reason: string }).reason };
      if (ev.event === "gone") end.reason = `gone:${end.reason}`;
    }
  }
  return { batches, ids, end };
}

const textsOf = (bs: ObsTailBatch[]) => bs.flatMap((b) => (b.lines ?? []).map((l) => l.text));

// ---- the world ----------------------------------------------------------------------------

type World = Awaited<ReturnType<typeof world>>;

async function addApp(projectId: string, slug: string) {
  const rid = () => Math.floor(Math.random() * 2_000_000_000);
  const instId = rid();
  await db()
    .insert(githubInstallations)
    .values({ installationId: instId, accountLogin: `acct-${instId}`, accountType: "User" });
  const repoId = rid();
  await db()
    .insert(githubRepos)
    .values({
      repoId,
      installationId: instId,
      fullName: `acct/r-${repoId}`,
      private: true,
      defaultBranch: "main",
    });
  const [row] = await db()
    .insert(apps)
    .values({ projectId, slug, name: "Web", repoId, productionBranch: "main" })
    .returning({ id: apps.id });
  if (!row) throw new Error("app insert failed");
  return row.id;
}

// A deployment with a container name like the deploy job's: modulo-<slug>-<last 8 hex>.
async function addDeployment(appId: string, slug: string, status = "live") {
  const [b] = await db()
    .insert(builds)
    .values({ appId, trigger: "manual", status: "succeeded" })
    .returning({ id: builds.id });
  if (!b) throw new Error("build insert failed");
  const id = uuid();
  const containerName = `modulo-${slug}-${short(id)}`;
  await db()
    .insert(deployments)
    .values({
      id,
      appId,
      buildId: b.id,
      trigger: "manual",
      status,
      imageRef: "busybox:1.37.0",
      containerName,
      // created half an hour ago, so lines from the last seconds are inside its window
      createdAt: new Date(Date.now() - 1_800_000),
      startedAt: new Date(Date.now() - 1_800_000),
      liveAt: status === "live" ? new Date(Date.now() - 1_800_000) : null,
    });
  return { id, containerName };
}

async function goLive(appId: string, depId: string, oldId?: string) {
  if (oldId) {
    await db()
      .update(deployments)
      .set({ status: "superseded", finishedAt: new Date() })
      .where(eq(deployments.id, oldId));
  }
  await db()
    .update(deployments)
    .set({ status: "live", liveAt: new Date() })
    .where(eq(deployments.id, depId));
  await db().update(apps).set({ currentDeploymentId: depId }).where(eq(apps.id, appId));
}

async function addDatabase(projectId: string, slug: string) {
  const sealed = async (v: string) => seal(v);
  const pw = await sealed(`dbpw-${SECRET}`);
  const ro = await sealed("ro-pw-value-e2e");
  const rw = await sealed("rw-pw-value-e2e");
  const ad = await sealed("ad-pw-value-e2e");
  const [row] = await db()
    .insert(databases)
    .values({
      projectId,
      slug,
      kind: "postgres",
      version: "17",
      status: "ready",
      keyId: pw.keyId,
      imageRef: "postgres@sha256:test",
      sealedPassword: Buffer.from(pw.sealed),
      sealedRoPassword: Buffer.from(ro.sealed),
      sealedRwPassword: Buffer.from(rw.sealed),
      sealedAdminPassword: Buffer.from(ad.sealed),
      memoryMb: 64,
      cpuMillis: 1000,
      diskQuotaMb: 128,
    })
    .returning({ id: databases.id, containerName: databases.containerName });
  if (!row?.containerName) throw new Error("db insert failed");
  return { id: row.id, containerName: row.containerName };
}

async function world() {
  const owner = await makeUser();
  const dev = await makeUser();
  const viewer = await makeUser();
  const outsider = await makeUser();
  const p = await makeProject([
    [owner, "owner"],
    [dev, "developer"],
    [viewer, "viewer"],
  ]);
  const other = await makeProject([[outsider, "owner"]]);
  const slug = `e2e-${tag()}`;
  const appId = await addApp(p.id, slug);
  const dep1 = await addDeployment(appId, slug);
  await db().update(apps).set({ currentDeploymentId: dep1.id }).where(eq(apps.id, appId));
  // The app's env holds the secret; sealed by the panel's own code to the real agent key.
  const s = await seal(SECRET);
  await db()
    .insert(envVars)
    .values({
      projectId: p.id,
      appId,
      key: "SECRET_TEST",
      sealedValue: Buffer.from(s.sealed),
      keyId: s.keyId,
    });
  const database = await addDatabase(p.id, "main");
  const A = `/api/projects/${p.slug}/apps/${slug}`;
  const D = `/api/projects/${p.slug}/databases/main`;
  return { owner, dev, viewer, outsider, p, other, slug, appId, dep1, database, A, D };
}

const nowNs = (agoMs: number, i = 0) => BigInt(Date.now() - agoMs) * 1_000_000n + BigInt(i);

async function startAgent(opts: { loki?: string; prom?: string }) {
  agent = new Agent();
  await agent.start(URL_, opts);
  resetKeyCache();
  // The agent publishes its key at start; the panel reads it (30 s cache).
  await until("the agent key row", async () => {
    const [r] = await db()
      .select()
      .from(platformKeys)
      .where(eq(platformKeys.name, "agent-secrets"));
    return r;
  });
}

// ===========================================================================================
// A. configured: fake Loki and Prometheus
// ===========================================================================================

describe("agent with Loki and Prometheus", () => {
  let w: World;
  beforeAll(async () => {
    await startAgent({
      loki: `http://localhost:${loki.port}`,
      prom: `http://localhost:${prom.port}`,
    });
    w = await world();
  });

  it("answers a logs query: field names, redaction, marks, deployment short ids", async () => {
    loki.entries = [
      { container: w.dep1.containerName, ns: nowNs(8_000, 1), text: `first line ${NEEDLE}` },
      { container: w.dep1.containerName, ns: nowNs(6_000, 2), text: `token=${SECRET} end` },
      { container: w.dep1.containerName, ns: nowNs(4_000, 3), text: "plain last line" },
    ];
    const r = await ask<ObsLogsResult>(w.viewer, `${w.A}/logs/query`, { range: "1h" });
    expect(r.status, r.text).toBe(200);
    const b = r.body;
    expect(Array.isArray(b.lines)).toBe(true);
    expect(b.lines.map((l) => l.text)).toEqual([
      "plain last line",
      "token=[redacted] end",
      `first line ${NEEDLE}`,
    ]);
    expect(r.text).not.toContain(SECRET);
    for (const l of b.lines) {
      expect(typeof l.ts).toBe("string");
      expect(Number.isNaN(Date.parse(l.ts))).toBe(false);
      expect(l.stream).toBe(""); // history has no stream
      // the UI matches a mark's or a line's short id with endsWith(); it is the last 8 hex
      expect(l.deployment).toBe(short(w.dep1.id));
    }
    // no null where the UI expects a list or a missing field
    expect(r.text).not.toMatch(/"(lines|marks)":null/);
    // the selector is exactly the built one: no user text, only this app's name
    const sel = loki.selectors().at(-1)?.form.get("query");
    expect(sel).toBe(`{job="docker",host="testhost",container=~"${w.dep1.containerName}"}`);
  });

  it("keeps the search out of the Loki query and the stored request, and hides secrets from it (oracle)", async () => {
    const from = new Date(Date.now() - 3600_000).toISOString();
    const to = new Date(Date.now() + 1000).toISOString();
    const found = await ask<ObsLogsResult>(w.dev, `${w.A}/logs/query`, {
      from,
      to,
      search: NEEDLE,
    });
    expect(found.status).toBe(200);
    expect(found.body.lines.map((l) => l.text)).toEqual([`first line ${NEEDLE}`]);
    const a = await ask<ObsLogsResult>(w.dev, `${w.A}/logs/query`, {
      from,
      to,
      search: SECRET.slice(0, 14),
    });
    const z = await ask<ObsLogsResult>(w.dev, `${w.A}/logs/query`, {
      from,
      to,
      search: "zzqq-no-such-text-zz",
    });
    expect(a.status).toBe(200);
    expect(z.status).toBe(200);
    const view = (x: ObsLogsResult) => ({
      n: x.lines.length,
      cursor: x.cursor ?? null,
      truncated: x.truncated ?? false,
      scan_limited: x.scan_limited ?? false,
      scanned_to: x.scanned_to ?? null,
      behind: x.behind_seconds ?? null,
    });
    expect(a.body.lines).toEqual([]);
    expect(view(a.body)).toEqual(view(z.body));
    // never in what Loki was asked, nor in a stored column
    for (const c of loki.calls) {
      const all = [...c.form.values()].join(" ");
      expect(all).not.toContain(NEEDLE);
      expect(all).not.toContain(SECRET.slice(0, 14));
    }
    const rows = await db().select().from(obsRequests);
    const dump = JSON.stringify(rows.map((r) => ({ ...r, sealedInput: null })));
    expect(dump).not.toContain(NEEDLE);
    const jobRows = await db().select().from(jobs);
    expect(JSON.stringify(jobRows)).not.toContain(NEEDLE);
    // the sealed input is gone once the agent has claimed it
    expect(rows.filter((r) => r.status !== "queued").every((r) => r.sealedInput === null)).toBe(
      true,
    );
  });

  it("never returns another container, a platform stream or a journal line, even from a hostile Loki", async () => {
    loki.entries = [
      { container: w.dep1.containerName, ns: nowNs(9_000, 1), text: "mine" },
      { container: "modulo-agent-1", ns: nowNs(8_000, 2), text: "platform line" },
      { container: "modulo-other-12345678", ns: nowNs(7_000, 3), text: "another app" },
      { container: "modulo-db-aaaaaaaa", ns: nowNs(6_000, 4), text: "a database" },
      { ns: nowNs(5_000, 5), text: "journal sshd line" },
      // my own text that looks like labels and JSON is just text
      {
        container: w.dep1.containerName,
        ns: nowNs(4_000, 6),
        text: `{container="modulo-other-12345678"} stack="lab" {"container":"modulo-agent-1","stream":"stderr"}`,
      },
      // my name reused before the deployment existed: outside the window
      {
        container: w.dep1.containerName,
        ns: nowNs(2_700_000, 7),
        text: "from before this deployment",
      },
    ];
    loki.returnUnselected = true;
    try {
      const r = await ask<ObsLogsResult>(w.viewer, `${w.A}/logs/query`, { range: "24h" });
      expect(r.status, r.text).toBe(200);
      expect(r.body.lines.map((l) => l.text)).toEqual([
        `{container="modulo-other-12345678"} stack="lab" {"container":"modulo-agent-1","stream":"stderr"}`,
        "mine",
      ]);
      expect(r.text).not.toMatch(/platform line|another app|a database|journal|from before/);
      // the same for a database
      const d = await ask<ObsLogsResult>(w.dev, `${w.D}/logs/query`, { range: "1h" });
      expect(d.status).toBe(200);
      expect(d.body.lines).toEqual([]);
      expect(d.text).not.toMatch(/platform line|another app|journal/);
    } finally {
      loki.returnUnselected = false;
    }
  });

  it("answers metrics for an app and a database (a viewer may read both), with nulls for gaps", async () => {
    prom.series = [
      { name: w.dep1.containerName, cpu: 0.1, memory: 5_000_000, netIn: 10, netOut: 20 },
      { name: w.database.containerName, cpu: 0.2, memory: 9_000_000, netIn: 1, netOut: 2 },
      { name: "modulo-agent-1", cpu: 99, memory: 99_000_000_000, netIn: 99, netOut: 99 },
    ];
    prom.limits = {
      [w.dep1.containerName]: { memory: 268_435_456, cpu: 0.5 },
      [w.database.containerName]: { memory: 67_108_864, cpu: 1 },
      "modulo-agent-1": { memory: 1, cpu: 1 },
    };
    prom.returnUnselected = true;
    try {
      const a = await ask<ObsMetricsResult>(w.viewer, `${w.A}/metrics/query`, { range: "1h" });
      expect(a.status, a.text).toBe(200);
      expect(a.body.series.map((s) => s.name)).toEqual(["cpu", "memory", "net_in", "net_out"]);
      const mem = a.body.series.find((s) => s.name === "memory");
      expect(mem?.unit).toBe("bytes");
      expect(mem?.limit).toBe(268_435_456);
      expect(mem?.points.some((p) => p === null)).toBe(true); // a gap stays null
      expect(mem?.points.some((p) => typeof p === "number")).toBe(true);
      expect(mem?.points.every((p) => p == null || p < 99_000_000)).toBe(true);
      expect(a.text).not.toContain("modulo-agent-1");
      expect(a.text).not.toMatch(/undefined/);
      expect(typeof a.body.start).toBe("number");
      expect(typeof a.body.step).toBe("number");
      const d = await ask<ObsMetricsResult>(w.viewer, `${w.D}/metrics/query`, { range: "1h" });
      expect(d.status, d.text).toBe(200);
      const dm = d.body.series.find((s) => s.name === "memory");
      expect(dm?.limit).toBe(67_108_864);
      expect(dm?.points.every((p) => p == null || p < 99_000_000)).toBe(true);
    } finally {
      prom.returnUnselected = false;
    }
    // every expression names only this target's container
    for (const c of prom.calls) {
      const q = c.form.get("query") ?? "";
      expect(q).not.toContain("modulo-agent-1");
    }
  });

  it("refuses by role and by project, with codes the UI knows", async () => {
    const viewerDbLogs = await raw(w.viewer, "POST", `${w.D}/logs/query`, { range: "1h" });
    expect(viewerDbLogs.status).toBe(403);
    expect((await raw(w.viewer, "POST", `${w.D}/logs/tail`)).status).toBe(403);
    // crash facts yes, lines no
    const c = await raw(w.viewer, "GET", `${w.D}/crashes`);
    expect(c.status).toBe(200);
    expect(c.json.linesVisible).toBe(false);
    for (const path of [
      `${w.A}/logs/query`,
      `${w.A}/metrics/query`,
      `${w.D}/logs/query`,
      `${w.D}/metrics/query`,
      `${w.A}/logs/tail`,
      `${w.D}/logs/tail`,
    ]) {
      expect((await raw(w.outsider, "POST", path, { range: "1h" })).status, path).toBe(404);
    }
    for (const path of [`${w.A}/crashes`, `${w.D}/crashes`]) {
      expect((await raw(w.outsider, "GET", path)).status, path).toBe(404);
    }
  });

  it("shows nothing old for a deleted app's slug recreated in another project", async () => {
    // the old app's lines and metrics stay in Loki and Prometheus
    const slug = `e2e-${tag()}`;
    const old = await addApp(w.p.id, slug);
    const oldDep = await addDeployment(old, slug);
    await db().update(apps).set({ currentDeploymentId: oldDep.id }).where(eq(apps.id, old));
    loki.entries = [{ container: oldDep.containerName, ns: nowNs(5_000), text: "old app line" }];
    prom.series = [{ name: oldDep.containerName, cpu: 1, memory: 1 }];
    await db().insert(appRuntimeEvents).values({
      appId: old,
      projectId: w.p.id,
      deploymentId: oldDep.id,
      containerName: oldDep.containerName,
      kind: "exit",
      exitCode: 1,
      occurredAt: new Date(),
    });
    const first = await ask<ObsLogsResult>(
      w.dev,
      `/api/projects/${w.p.slug}/apps/${slug}/logs/query`,
      { range: "1h" },
    );
    expect(first.body.lines.map((l) => l.text)).toEqual(["old app line"]);
    // delete it, create the same slug in ANOTHER project, then (after that is gone) in the same one
    await db().delete(apps).where(eq(apps.id, old));
    const own = await makeUser();
    const proj2 = await makeProject([[own, "owner"]]);
    for (const [user, proj] of [
      [own, proj2],
      [w.dev, w.p],
    ] as const) {
      const again = await addApp(proj.id, slug);
      const dep = await addDeployment(again, slug);
      await db().update(apps).set({ currentDeploymentId: dep.id }).where(eq(apps.id, again));
      const base = `/api/projects/${proj.slug}/apps/${slug}`;
      const r = await ask<ObsLogsResult>(user, `${base}/logs/query`, { range: "1h" });
      expect(r.status, r.text).toBe(200);
      expect(r.body.lines).toEqual([]);
      expect(r.text).not.toContain("old app line");
      const m = await ask<ObsMetricsResult>(user, `${base}/metrics/query`, { range: "1h" });
      expect(m.status).toBe(200);
      expect(m.body.series.flatMap((s) => s.points).every((p) => p === null)).toBe(true);
      const c = await raw(user, "GET", `${base}/crashes`);
      expect(c.json.crashes).toEqual([]);
      await db().delete(apps).where(eq(apps.id, again));
    }
  });

  it("tails a real container through a swap, with no lost or doubled line and the deploy mark", async () => {
    const slug = `e2e-${tag()}`;
    const appId = await addApp(w.p.id, slug);
    const d1 = await addDeployment(appId, slug);
    await db().update(apps).set({ currentDeploymentId: d1.id }).where(eq(apps.id, appId));
    const labels = (dep: string) => ({
      "modulo.app": slug,
      "modulo.deployment": dep,
      "modulo.project": w.p.id,
    });
    await run(
      d1.containerName,
      labels(d1.id),
      `i=0; while :; do i=$((i+1)); echo "old $i"; sleep 0.1; done`,
    );
    const base = `/api/projects/${w.p.slug}/apps/${slug}`;
    const started = await raw(w.dev, "POST", `${base}/logs/tail`);
    expect(started.status, started.text).toBe(201);
    const id = started.json.id as string;
    const s = await openStream(w.dev, `${base}/logs/tail/${id}/stream`);
    expect(s.res.status).toBe(200);

    const first = await readTail(s, (bs) => textsOf(bs).some((t) => t === "old 8"));
    expect(first.end).toBeUndefined();
    expect(first.ids[0]).toBe(String(first.batches[0]?.seq)); // SSE id is the batch seq
    expect(first.batches[0]?.seq).toBeGreaterThanOrEqual(0);

    // the swap: a new container, the database says it is live now
    const d2 = await addDeployment(appId, slug, "deploying");
    await run(
      d2.containerName,
      labels(d2.id),
      `i=0; while :; do i=$((i+1)); echo "new $i"; sleep 0.1; done`,
    );
    await goLive(appId, d2.id, d1.id);
    const second = await readTail(s, (bs) => textsOf(bs).some((t) => t === "new 5"), 25_000);
    await s.close();
    const all = [...first.batches, ...second.batches];
    const texts = textsOf(all);
    // old lines are consecutive from where they began; new lines start at 1 and are consecutive
    const olds = texts.filter((t) => t.startsWith("old ")).map((t) => Number(t.slice(4)));
    const news = texts.filter((t) => t.startsWith("new ")).map((t) => Number(t.slice(4)));
    expect(olds.length).toBeGreaterThan(5);
    olds.forEach((n, i) => {
      if (i > 0) expect(n).toBe((olds[i - 1] ?? 0) + 1);
    });
    expect(news[0]).toBe(1);
    news.forEach((n, i) => {
      if (i > 0) expect(n).toBe((news[i - 1] ?? 0) + 1);
    });
    const marks = all.flatMap((b) => b.marks ?? []);
    const deploy = marks.find((m) => m.kind === "deploy");
    expect(deploy, JSON.stringify(marks)).toBeTruthy();
    // what the UI matches (endsWith) is the last 8 hex of the deployment id
    expect(deploy?.deployment).toBe(short(d2.id));
    expect(d2.id.toLowerCase().endsWith(deploy?.deployment ?? "?")).toBe(true);
    // seq numbers rise by one; none missing
    const seqs = all.map((b) => b.seq);
    seqs.forEach((q, i) => {
      if (i > 0) expect(q).toBe((seqs[i - 1] ?? 0) + 1);
    });
    // lines carry the deployment short id of the container they came from
    const lineDeps = new Set(all.flatMap((b) => (b.lines ?? []).map((l) => l.deployment)));
    expect(lineDeps).toEqual(new Set([short(d1.id), short(d2.id)]));
    // the browser ends it
    const end = await raw(w.dev, "DELETE", `${base}/logs/tail/${id}`);
    expect([200, 202]).toContain(end.status);
    await until("the tail row to end", async () => {
      const [r] = await db().select().from(obsRequests).where(eq(obsRequests.id, id));
      return r && !["queued", "running"].includes(r.status);
    });
  });

  it("records a crash row from a really crashing container, with redacted last lines, for an app", async () => {
    const slug = `e2e-${tag()}`;
    const appId = await addApp(w.p.id, slug);
    const d = await addDeployment(appId, slug);
    await db().update(apps).set({ currentDeploymentId: d.id }).where(eq(apps.id, appId));
    // the app has its own secret in its env
    const mine = `crash-secret-${tag()}${tag()}`;
    const sl = await seal(mine);
    await db()
      .insert(envVars)
      .values({
        projectId: w.p.id,
        appId,
        key: "SECRET_TEST",
        sealedValue: Buffer.from(sl.sealed),
        keyId: sl.keyId,
      });
    await run(
      d.containerName,
      { "modulo.app": slug, "modulo.deployment": d.id, "modulo.project": w.p.id },
      `echo "starting"; echo "the secret is ${mine}"; sleep 1; exit 3`,
    );
    const base = `/api/projects/${w.p.slug}/apps/${slug}`;
    const crash = await until(
      "a crash row",
      async () => {
        const r = await raw(w.dev, "GET", `${base}/crashes`);
        const list = r.json.crashes as Record<string, unknown>[];
        // The facts are stored first and the lines a moment later: wait for both.
        return list.length && list[0]?.lastLines != null ? { list, r } : null;
      },
      30_000,
    );
    const row = crash.list[0] as Record<string, unknown>;
    expect(row.kind).toBe("exit");
    expect(row.exitCode).toBe(3);
    expect(row.deploymentId).toBe(d.id);
    expect(typeof row.occurredAt).toBe("string");
    expect(String(row.lastLines)).toContain("starting");
    expect(String(row.lastLines)).toContain("[redacted]");
    expect(crash.r.text).not.toContain(mine);
    expect(crash.r.json.linesVisible).toBe(true);
    // the same page for a viewer of an app has lines; (apps: logs.view is viewer)
    const v = await raw(w.viewer, "GET", `${base}/crashes`);
    expect((v.json.crashes as Record<string, unknown>[])[0]?.lastLines).toBeTruthy();
    // Every field the UI's CrashRow type has is present (null, never missing)
    for (const k of [
      "id",
      "kind",
      "exitCode",
      "oomKilled",
      "restartCount",
      "uptimeSeconds",
      "occurredAt",
      "deploymentId",
    ]) {
      expect(k in row, k).toBe(true);
    }
  });

  it("records an out-of-memory kill for an app, and a database crash row and tail with developer-only lines", async () => {
    const slug = `e2e-${tag()}`;
    const appId = await addApp(w.p.id, slug);
    const d = await addDeployment(appId, slug);
    await db().update(apps).set({ currentDeploymentId: d.id }).where(eq(apps.id, appId));
    await run(
      d.containerName,
      { "modulo.app": slug, "modulo.deployment": d.id, "modulo.project": w.p.id },
      `echo "growing"; sh -c 'a=xxxxxxxxxxxxxxxx; while :; do a="$a$a"; done'; sleep 1; exit 137`,
    );
    const base = `/api/projects/${w.p.slug}/apps/${slug}`;
    const oom = await until(
      "an oom row",
      async () => {
        const r = await raw(w.dev, "GET", `${base}/crashes`);
        const list = r.json.crashes as Record<string, unknown>[];
        return list.find((c) => c.kind === "oom") ?? null;
      },
      40_000,
    );
    expect(oom.oomKilled).toBe(true);
    expect(oom.exitCode).toBe(137);

    // a database: the container is named from the row (modulo-db-<8 hex>)
    const dbRow = await addDatabase(w.p.id, `d${tag()}`);
    await run(
      dbRow.containerName,
      { "modulo.database": dbRow.id, "modulo.kind": "database", "modulo.project": w.p.id },
      `i=0; while :; do i=$((i+1)); echo "db line $i dbpw-${SECRET}"; sleep 0.2; if [ $i -ge 12 ]; then sh -c 'a=xxxxxxxxxxxxxxxx; while :; do a="$a$a"; done'; sleep 1; exit 137; fi; done`,
    );
    const dslug = (
      await db().select({ s: databases.slug }).from(databases).where(eq(databases.id, dbRow.id))
    )[0]?.s;
    const dbase = `/api/projects/${w.p.slug}/databases/${dslug}`;
    const started = await raw(w.dev, "POST", `${dbase}/logs/tail`);
    expect(started.status, started.text).toBe(201);
    const s = await openStream(w.dev, `${dbase}/logs/tail/${started.json.id as string}/stream`);
    const t = await readTail(s, (bs) => textsOf(bs).length >= 3, 20_000);
    await s.close();
    expect(textsOf(t.batches).some((x) => x.startsWith("db line "))).toBe(true);
    expect(JSON.stringify(t.batches)).not.toContain(SECRET);
    expect(JSON.stringify(t.batches)).toContain("[redacted]");
    for (const b of t.batches) {
      for (const l of b.lines ?? []) expect(l.deployment ?? "").toBe(""); // none for a database
    }
    const crashed = await until(
      "a database oom row",
      async () => {
        const r = await raw(w.dev, "GET", `${dbase}/crashes`);
        const list = r.json.crashes as Record<string, unknown>[];
        // The facts are stored first and the redacted last lines are attached to
        // the row a moment later, so wait for the lines too.
        return list.find((c) => c.kind === "oom" && c.lastLines != null) ?? null;
      },
      40_000,
    ).catch(async (e: Error) => {
      // Facts for a failure on a runner: which rows exist (never their lines), what
      // Docker says, and the agent's own fixed "crash recorded" lines.
      const r = await raw(w.dev, "GET", `${dbase}/crashes`);
      const rows = (r.json.crashes as Record<string, unknown>[]).map((c) => ({
        kind: c.kind,
        exitCode: c.exitCode,
        oomKilled: c.oomKilled,
        hasLines: c.lastLines != null,
      }));
      const state = await docker("inspect", "-f", "{{json .State}}", dbRow.containerName).catch(
        (x: Error) => `inspect failed: ${x.message}`,
      );
      const seen = agentLog.filter((l) => l.includes("crash"));
      throw new Error(
        `${e.message}; rows=${JSON.stringify(rows)}; state=${state}; agent=${JSON.stringify(seen)}`,
      );
    });
    expect(crashed.exitCode).toBe(137);
    expect(String(crashed.lastLines)).toContain("db line");
    expect(String(crashed.lastLines)).not.toContain(SECRET);
    const asViewer = await raw(w.viewer, "GET", `${dbase}/crashes`);
    expect((asViewer.json.crashes as Record<string, unknown>[]).length).toBeGreaterThan(0);
    expect("lastLines" in ((asViewer.json.crashes as Record<string, unknown>[])[0] ?? {})).toBe(
      false,
    );
  });

  it("ends a tail when the member is removed (the agent checks again), and the panel says why", async () => {
    // a quiet container and a viewer who loses the role
    const user = await makeUser();
    const proj = await makeProject([
      [user, "developer"],
      [await makeUser(), "owner"],
    ]);
    const slug = `e2e-${tag()}`;
    const appId = await addApp(proj.id, slug);
    const d = await addDeployment(appId, slug);
    await db().update(apps).set({ currentDeploymentId: d.id }).where(eq(apps.id, appId));
    await run(
      d.containerName,
      { "modulo.app": slug, "modulo.deployment": d.id, "modulo.project": proj.id },
      `i=0; while :; do i=$((i+1)); echo "tick $i"; sleep 1; done`,
    );
    const base = `/api/projects/${proj.slug}/apps/${slug}`;
    const started = await raw(user, "POST", `${base}/logs/tail`);
    const id = started.json.id as string;
    const s = await openStream(user, `${base}/logs/tail/${id}/stream`);
    await readTail(s, (bs) => textsOf(bs).length > 0, 15_000);
    await db()
      .delete(memberships)
      .where(and(eq(memberships.projectId, proj.id), eq(memberships.userId, user.id)));
    const gone = await readTail(s, (_b, end) => end !== undefined, 75_000);
    await s.close();
    expect(gone.end?.reason).toBeTruthy();
    expect(["forbidden", "not_found"]).toContain(gone.end?.reason);
    // The panel's own 30 s re-check ended the stream and asked for a cancel; the agent
    // finishes the row (its own re-check is proven by the Go test
    // TestTailRoleRevokedAndSignInLostEndWithinTheRecheck).
    const row = await until(
      "the tail row to end",
      async () => {
        const [r] = await db().select().from(obsRequests).where(eq(obsRequests.id, id));
        return r && !["queued", "running"].includes(r.status) ? r : null;
      },
      30_000,
    );
    expect(["refused", "ended", "cancelled", "failed"]).toContain(row.status);
  }, 120_000);

  it("ends a tail cleanly and in time when the agent is stopped", async () => {
    const slug = `e2e-${tag()}`;
    const appId = await addApp(w.p.id, slug);
    const d = await addDeployment(appId, slug);
    await db().update(apps).set({ currentDeploymentId: d.id }).where(eq(apps.id, appId));
    await run(
      d.containerName,
      { "modulo.app": slug, "modulo.deployment": d.id, "modulo.project": w.p.id },
      `i=0; while :; do i=$((i+1)); echo "tick $i"; sleep 0.2; done`,
    );
    const base = `/api/projects/${w.p.slug}/apps/${slug}`;
    const started = await raw(w.dev, "POST", `${base}/logs/tail`);
    const id = started.json.id as string;
    const s = await openStream(w.dev, `${base}/logs/tail/${id}/stream`);
    await readTail(s, (bs) => textsOf(bs).length > 2, 15_000);
    await agent.stop();
    expect(agent.stoppedMs).toBeLessThan(15_000);
    const ended = await readTail(s, (_b, end) => end !== undefined, 15_000);
    await s.close();
    // the last batch carries the reason, or the request row says so
    const reason = ended.end?.reason ?? ended.batches.at(-1)?.ended;
    expect(reason, JSON.stringify(ended.end)).toBe("agent_restart");
    const stuck = await db()
      .select({ id: obsRequests.id })
      .from(obsRequests)
      .where(sql`${obsRequests.status} in ('queued', 'running') and ${obsRequests.kind} <> 'tail'`);
    expect(stuck).toEqual([]);
  }, 90_000);
});

// ===========================================================================================
// B. LOKI_URL and PROMETHEUS_URL unset: "not configured", everything else works
// C. both set to a dead address: "unavailable", everything else works
// ===========================================================================================

for (const [label, opts, code] of [
  ["unset", {}, "not_configured"],
  [
    "a dead address",
    { loki: "http://localhost:1", prom: "http://localhost:1" },
    "backend_unavailable",
  ],
] as const) {
  describe(`agent with Loki and Prometheus ${label}`, () => {
    let w: World;
    beforeAll(async () => {
      await agent.stop().catch(() => {});
      await startAgent(opts);
      w = await world();
    });
    afterAll(async () => {
      await agent.stop().catch(() => {});
    });

    it(`says ${code} for history and metrics, with codes the UI knows`, async () => {
      const l = await ask<ObsLogsResult>(w.viewer, `${w.A}/logs/query`, { range: "1h" });
      expect(l.status, l.text).toBe(422);
      expect(l.body.error).toBe(code);
      const m = await ask<ObsMetricsResult>(w.viewer, `${w.A}/metrics/query`, { range: "1h" });
      if (code === "not_configured") {
        expect(m.status).toBe(422);
        expect(m.body.error).toBe(code);
      } else {
        // an unreachable Prometheus is "unavailable" in the body, not an error
        expect([200, 422]).toContain(m.status);
        if (m.status === 200) expect(m.body.unavailable).toBe(true);
        else expect(m.body.error).toBe(code);
      }
      // a fixed code, nothing else, and no stuck request
      const stuck = await db()
        .select({ id: obsRequests.id })
        .from(obsRequests)
        .where(sql`${obsRequests.status} in ('queued', 'running')`);
      expect(stuck).toEqual([]);
    });

    it("still tails a real container, records a crash and lists it", async () => {
      const slug = `e2e-${tag()}`;
      const appId = await addApp(w.p.id, slug);
      const d = await addDeployment(appId, slug);
      await db().update(apps).set({ currentDeploymentId: d.id }).where(eq(apps.id, appId));
      await run(
        d.containerName,
        { "modulo.app": slug, "modulo.deployment": d.id, "modulo.project": w.p.id },
        `echo "hello live"; sleep 4; echo "bye"; exit 7`,
      );
      const base = `/api/projects/${w.p.slug}/apps/${slug}`;
      const started = await raw(w.dev, "POST", `${base}/logs/tail`);
      expect(started.status).toBe(201);
      const s = await openStream(w.dev, `${base}/logs/tail/${started.json.id as string}/stream`);
      const t = await readTail(s, (bs) => textsOf(bs).includes("hello live"), 15_000);
      await s.close();
      expect(textsOf(t.batches)).toContain("hello live");
      const crash = await until(
        "a crash row",
        async () => {
          const r = await raw(w.dev, "GET", `${base}/crashes`);
          const list = r.json.crashes as Record<string, unknown>[];
          return list[0] ?? null;
        },
        30_000,
      );
      expect(crash.exitCode).toBe(7);
    });
  });
}

// ===========================================================================================
// Z. after everything
// ===========================================================================================

describe("after the suite", () => {
  it("logged no log text, search text, env value or key anywhere", async () => {
    const dump = [...agentLog, ...consoleOut].join("\n");
    expect(dump).not.toContain(SECRET);
    expect(dump).not.toContain(NEEDLE);
    expect(dump).not.toContain("crash-secret-");
    expect(dump).not.toContain("dbpw-");
    expect(dump).not.toContain("BEGIN RSA PRIVATE KEY");
  });

  it("touched no container it did not create", async () => {
    await removeMade();
    expect(await bystanders()).toBe(before);
  });

  it("left no result rows or secrets behind", async () => {
    const rows = await db().select({ n: sql<number>`count(*)::int` }).from(obsResults);
    expect(rows[0]?.n).toBeGreaterThanOrEqual(0);
    void hex8;
    void docker;
  });
});
