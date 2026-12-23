// Pieces of the end-to-end suite: fake Loki and Prometheus servers, the real agent
// process, and real (tiny, locked-down) Docker containers. Everything the agent
// may touch is named after this run: containers `modulo-e2e-*` (apps) or the
// generated `modulo-db-<8 hex>` of a database row this suite created, no published
// ports, small memory limits, removed afterwards.

import { type ChildProcess, execFile, spawn } from "node:child_process";
import { generateKeyPairSync, randomBytes, randomUUID } from "node:crypto";
import { mkdtempSync, rmSync } from "node:fs";
import { createServer, type Server } from "node:http";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { promisify } from "node:util";
import { db, jobs } from "@server/db";
import { sql } from "drizzle-orm";

const execFileP = promisify(execFile);

export const sleep = (ms: number) => new Promise<void>((r) => setTimeout(r, ms));

export async function until<T>(
  what: string,
  fn: () => Promise<T | null | undefined | false> | T | null | undefined | false,
  ms = 20_000,
  every = 100,
): Promise<T> {
  const end = Date.now() + ms;
  for (;;) {
    const v = await fn();
    if (v) return v;
    if (Date.now() > end) throw new Error(`timed out waiting for: ${what}`);
    await sleep(every);
  }
}

// ---- fake Loki ------------------------------------------------------------------------

export type LokiEntry = {
  container?: string; // the container label (absent: a journal-like stream)
  extra?: Record<string, string>;
  ns: bigint;
  text: string;
  stream?: "stdout" | "stderr";
};

export type Call = { path: string; form: URLSearchParams };

export class FakeLoki {
  entries: LokiEntry[] = [];
  calls: Call[] = [];
  // A hostile Loki that ignores the selector and answers with everything it holds.
  returnUnselected = false;
  down = false;
  ready = true;
  server!: Server;
  port = 0;

  async start() {
    this.server = createServer((req, res) => {
      let body = "";
      req.on("data", (c) => {
        body += c;
      });
      req.on("end", () => {
        const url = new URL(req.url ?? "/", "http://x");
        if (this.down) {
          res.statusCode = 503;
          res.end("down");
          return;
        }
        if (url.pathname === "/ready") {
          res.statusCode = this.ready ? 200 : 503;
          res.end("ready");
          return;
        }
        const form = new URLSearchParams(body || url.search);
        this.calls.push({ path: url.pathname, form });
        if (url.pathname !== "/loki/api/v1/query_range") {
          res.statusCode = 404;
          res.end();
          return;
        }
        res.setHeader("content-type", "application/json");
        res.end(JSON.stringify(this.answer(form)));
      });
    });
    await new Promise<void>((r) => this.server.listen(0, "127.0.0.1", r));
    this.port = (this.server.address() as { port: number }).port;
  }

  private answer(form: URLSearchParams) {
    const sel = form.get("query") ?? "";
    const m = /container=~"([^"]*)"/.exec(sel);
    const names = new Set((m?.[1] ?? "").split("|"));
    const start = BigInt(form.get("start") ?? "0");
    const end = BigInt(form.get("end") ?? "0");
    const limit = Number(form.get("limit") ?? "1000");
    const backward = form.get("direction") !== "forward";
    let list = this.entries.filter((e) => e.ns >= start && e.ns < end);
    if (!this.returnUnselected) list = list.filter((e) => e.container && names.has(e.container));
    list.sort((a, b) => (a.ns === b.ns ? 0 : a.ns < b.ns ? -1 : 1) * (backward ? -1 : 1));
    list = list.slice(0, limit);
    const groups = new Map<string, { stream: Record<string, string>; values: string[][] }>();
    for (const e of list) {
      const stream: Record<string, string> = {
        job: "docker",
        host: "testhost",
        ...(e.container ? { container: e.container } : { unit: "ssh.service" }),
        ...(e.stream ? { stream: e.stream } : {}),
        ...(e.extra ?? {}),
      };
      const key = JSON.stringify(stream);
      let g = groups.get(key);
      if (!g) {
        g = { stream, values: [] };
        groups.set(key, g);
      }
      g.values.push([e.ns.toString(), e.text]);
    }
    return { status: "success", data: { resultType: "streams", result: [...groups.values()] } };
  }

  selectors() {
    return this.calls.filter((c) => c.path === "/loki/api/v1/query_range");
  }

  async stop() {
    await new Promise<void>((r) => this.server.close(() => r()));
  }
}

// ---- fake Prometheus --------------------------------------------------------------------

export type PromSeries = {
  name: string;
  cpu?: number;
  memory?: number;
  netIn?: number;
  netOut?: number;
};

export class FakeProm {
  series: PromSeries[] = [];
  limits: Record<string, { memory?: number; cpu?: number }> = {};
  calls: Call[] = [];
  returnUnselected = false;
  down = false;
  server!: Server;
  port = 0;

  async start() {
    this.server = createServer((req, res) => {
      let body = "";
      req.on("data", (c) => {
        body += c;
      });
      req.on("end", () => {
        const url = new URL(req.url ?? "/", "http://x");
        if (this.down) {
          res.statusCode = 503;
          res.end("down");
          return;
        }
        if (url.pathname === "/-/ready") {
          res.end("ready");
          return;
        }
        const form = new URLSearchParams(body || url.search);
        this.calls.push({ path: url.pathname, form });
        res.setHeader("content-type", "application/json");
        if (url.pathname === "/api/v1/query_range") res.end(JSON.stringify(this.range(form)));
        else if (url.pathname === "/api/v1/query") res.end(JSON.stringify(this.instant(form)));
        else {
          res.statusCode = 404;
          res.end();
        }
      });
    });
    await new Promise<void>((r) => this.server.listen(0, "127.0.0.1", r));
    this.port = (this.server.address() as { port: number }).port;
  }

  private names(expr: string): Set<string> {
    const m = /name=~"([^"]*)"/.exec(expr);
    return new Set((m?.[1] ?? "").split("|"));
  }

  private pick(expr: string): "cpu" | "memory" | "netIn" | "netOut" {
    if (expr.includes("container_cpu_usage_seconds_total")) return "cpu";
    if (expr.includes("container_memory_working_set_bytes")) return "memory";
    if (expr.includes("container_network_receive_bytes_total")) return "netIn";
    return "netOut";
  }

  private range(form: URLSearchParams) {
    const expr = form.get("query") ?? "";
    const start = Number(form.get("start"));
    const end = Number(form.get("end"));
    const step = Number(form.get("step"));
    const want = this.names(expr);
    const kind = this.pick(expr);
    const result = this.series
      .filter((s) => this.returnUnselected || want.has(s.name))
      .filter((s) => s[kind] !== undefined)
      .map((s) => {
        const values: [number, string][] = [];
        // The last few steps only: older ones are before the container existed.
        for (let t = end; t >= start && values.length < 6; t -= step) {
          values.unshift([t, String((s[kind] as number) + values.length)]);
        }
        return { metric: { name: s.name }, values };
      });
    return { status: "success", data: { resultType: "matrix", result } };
  }

  private instant(form: URLSearchParams) {
    const expr = form.get("query") ?? "";
    const at = Number(form.get("time"));
    const want = this.names(expr);
    const mem = expr.includes("container_spec_memory_limit_bytes");
    const result = Object.entries(this.limits)
      .filter(([n, l]) => (this.returnUnselected || want.has(n)) && (mem ? l.memory : l.cpu))
      .map(([n, l]) => ({ metric: { name: n }, value: [at, String(mem ? l.memory : l.cpu)] }));
    return { status: "success", data: { resultType: "vector", result } };
  }

  async stop() {
    await new Promise<void>((r) => this.server.close(() => r()));
  }
}

// ---- the real agent ---------------------------------------------------------------------

export type AgentOpts = { loki?: string; prom?: string };

// What the agent printed. Kept for the "nothing secret is logged" check.
export const agentLog: string[] = [];

// The keys volume outlives an agent restart, as on the server: a new key would strand
// every sealed value (the agent refuses to replace the published key then).
const sharedDir = mkdtempSync(join(tmpdir(), "e2e-keys-"));
const agentDirs: string[] = [];

export class Agent {
  proc!: ChildProcess;
  dir = (() => {
    const d = mkdtempSync(join(tmpdir(), "e2e-agent-"));
    agentDirs.push(d);
    return d;
  })();
  exited: Promise<number | null> | null = null;
  startedAt = 0;
  stoppedMs = 0;

  async start(url: string, opts: AgentOpts) {
    const { privateKey } = generateKeyPairSync("rsa", { modulusLength: 2048 });
    const env: Record<string, string> = {
      PATH: process.env.PATH ?? "",
      HOME: this.dir,
      DATABASE_URL: url,
      APP_DOMAIN: "platform.test",
      OBS_HOST_LABEL: "testhost",
      GITHUB_APP_ID: "1",
      GITHUB_APP_PRIVATE_KEY: privateKey.export({ type: "pkcs1", format: "pem" }).toString(),
      REGISTRY_PASSWORD: "e2e-not-a-password",
      REGISTRY_USER: "e2e",
      REGISTRY_PUSH_HOST: "127.0.0.1:5999",
      REGISTRY_PULL_HOST: "127.0.0.1:5999",
      PANEL_BASE_URL: "http://127.0.0.1:3999",
      RAILPACK_BIN: "/nonexistent/railpack",
      KEYS_DIR: sharedDir,
      TRAEFIK_ROUTES_DIR: join(this.dir, "routes"),
      WORK_DIR: join(this.dir, "work"),
      // Nothing here may reach a real service or a container this suite did not make.
      BUILDKIT_ADDR: "unix:///nonexistent/e2e-buildkit.sock",
      TRAEFIK_CONTAINER: "e2e-no-traefik",
      OBS_SELF_CONTAINER: "e2e-no-self",
      DEPLOY_GRACE: "1h",
      LOG_LEVEL: "debug",
      ...(opts.loki ? { LOKI_URL: opts.loki } : {}),
      ...(opts.prom ? { PROMETHEUS_URL: opts.prom } : {}),
    };
    const { mkdirSync } = await import("node:fs");
    for (const d of ["routes", "work"]) mkdirSync(join(this.dir, d), { recursive: true });
    this.proc = spawn(process.env.E2E_AGENT_BIN ?? "", [], {
      env,
      stdio: ["ignore", "pipe", "pipe"],
    });
    const onData = (b: Buffer) => agentLog.push(...b.toString().split("\n").filter(Boolean));
    this.proc.stdout?.on("data", onData);
    this.proc.stderr?.on("data", onData);
    this.exited = new Promise((r) => this.proc.once("exit", (c) => r(c)));
    this.startedAt = agentLog.length;
    try {
      await until(
        "the agent to say it is ready",
        () => agentLog.slice(this.startedAt).some((l) => l.includes("agent ready")),
        30_000,
      );
    } catch (e) {
      throw new Error(
        `${(e as Error).message}\n${agentLog.slice(this.startedAt).slice(-8).join("\n")}`,
      );
    }
  }

  lines() {
    return agentLog.slice(this.startedAt);
  }

  async stop(signal: NodeJS.Signals = "SIGTERM") {
    if (!this.proc || this.proc.exitCode !== null) return;
    const t0 = Date.now();
    this.proc.kill(signal);
    const code = await Promise.race([this.exited, sleep(40_000).then(() => "timeout" as const)]);
    this.stoppedMs = Date.now() - t0;
    if (code === "timeout") {
      this.proc.kill("SIGKILL");
      throw new Error("the agent did not stop within 40 s");
    }
  }

  cleanup() {
    for (const d of agentDirs.splice(0)) rmSync(d, { recursive: true, force: true });
    rmSync(sharedDir, { recursive: true, force: true });
  }
}

// ---- Docker -----------------------------------------------------------------------------

const made: string[] = [];

export async function docker(...args: string[]) {
  const { stdout } = await execFileP("docker", args, { maxBuffer: 16 << 20 });
  return stdout.trim();
}

// A locked-down test container: no network, no published port, 16 MB, 32 pids.
export async function run(
  name: string,
  labels: Record<string, string>,
  script: string,
  extra: string[] = [],
) {
  const args = [
    "run",
    "-d",
    "--name",
    name,
    "--label",
    "e2e.test=1",
    ...Object.entries(labels).flatMap(([k, v]) => ["--label", `${k}=${v}`]),
    "--network",
    "none",
    "--memory",
    "16m",
    "--memory-swap",
    "16m",
    "--pids-limit",
    "32",
    "--cap-drop",
    "ALL",
    "--security-opt",
    "no-new-privileges",
    ...extra,
    "busybox:1.37.0",
    "sh",
    "-c",
    script,
  ];
  made.push(name);
  return docker(...args);
}

export async function removeMade() {
  for (const n of made.splice(0)) await docker("rm", "-f", "-v", n).catch(() => {});
  // Anything else this suite labelled (a crash loop may have restarted one).
  // And what an earlier killed run left: only by this suite's own marker label or
  // its own name prefix (modulo-e2e-), never anything else.
  for (const filter of ["label=e2e.test=1", "name=^modulo-e2e-"]) {
    const left = await docker("ps", "-aq", "--filter", filter).catch(() => "");
    for (const id of left.split("\n").filter(Boolean))
      await docker("rm", "-f", "-v", id).catch(() => {});
  }
}

// Names and ids of the containers on this machine that are not ours: they must be
// untouched after the run (reconcile and prune must not reach them).
// The agent's database reconcile makes a project network (proj_<project id>) for a
// database row it looks at; remove the ones for this suite's projects.
export async function removeProjectNetworks(projectIds: string[]) {
  for (const id of projectIds) await docker("network", "rm", `proj_${id}`).catch(() => {});
}

export async function bystanders(): Promise<string> {
  const ours = new Set(
    (await docker("ps", "-aq", "--no-trunc", "--filter", "label=e2e.test=1"))
      .split("\n")
      .filter(Boolean),
  );
  const out = await docker("ps", "-a", "--no-trunc", "--format", "{{.ID}} {{.Names}} {{.State}}");
  return (
    out
      .split("\n")
      // Only Modulo's own and the database test containers: other work on this machine
      // starts and stops unrelated containers all the time.
      .filter((l) => /^\S+ (modulo-|test-)/.test(l) && !ours.has(l.split(" ")[0] ?? ""))
      .sort()
      .join("\n")
  );
}

// ---- rows ---------------------------------------------------------------------------------

export const hex8 = () => randomBytes(4).toString("hex");
export const short = (id: string) => id.replace(/-/g, "").slice(-8);

// A throwaway job row so the agent's daily prune is not due when it starts (the
// prune would otherwise run on the first start of an empty database).
export async function markPruneDone() {
  await db().insert(jobs).values({ type: "prune_build_cache", status: "succeeded", payload: {} });
  await db().execute(sql`update jobs set finished_at = now() where type = 'prune_build_cache'`);
}

export const uuid = () => randomUUID();
