import { readdirSync, readFileSync } from "node:fs";
import { join } from "node:path";
import { describe, expect, it } from "vitest";

// No panel route accepts a field that could change how a
// container is built. The panel only writes rows; the agent builds the container
// from fixed code. This is a static check on the route files' zod schemas, so a
// new input field of this kind shows up as a failing test in a review.
const ROUTES = join(__dirname, "..", "src", "server", "routes");

// Docker options (and modulo.yml/compose spellings of them) that must never be an
// input field of any route.
const FORBIDDEN = [
  "privileged",
  "capAdd",
  "cap_add",
  "capDrop",
  "cap_drop",
  "devices",
  "device",
  "volumes",
  "volume",
  "binds",
  "mounts",
  "mount",
  "networkMode",
  "network_mode",
  "network",
  "networks",
  "pid",
  "pidMode",
  "pid_mode",
  "ipc",
  "ipcMode",
  "securityOpt",
  "security_opt",
  "usernsMode",
  "user",
  "uid",
  "gid",
  "ports",
  "publish",
  "expose",
  "hostPort",
  "extraHosts",
  "extra_hosts",
  "sysctls",
  "ulimits",
  "entrypoint",
  "command",
  "cmd",
  "image",
  "imageRef",
  "dockerfile",
  "pidsLimit",
  "labels",
  "restart",
  "restartPolicy",
  "hostConfig",
  "tmpfs",
  "shmSize",
];

// `user` in dbaccess.ts is the id of a panel user whose database access to remove,
// not a container user.
const ALLOWED: Record<string, string[]> = { "dbaccess.ts": ["user"] };

const sources = readdirSync(ROUTES)
  .filter((n) => n.endsWith(".ts"))
  .map((n) => ({ name: n, text: readFileSync(join(ROUTES, n), "utf8") }));

describe("no route takes a container option as input", () => {
  it("reads the route files", () => {
    expect(sources.length).toBeGreaterThan(10);
  });

  it("has no zod field named like a Docker option", () => {
    // A key followed by a zod value: `privileged: z.boolean()`, `"cap_add": z.array(...)`.
    const keyRe = (k: string) =>
      new RegExp(`(^|[\\s{,])["']?${k}["']?\\??\\s*:\\s*(z|limits|[a-zA-Z]+Schema)\\b`, "m");
    for (const s of sources) {
      for (const k of FORBIDDEN.filter((f) => !ALLOWED[s.name]?.includes(f))) {
        expect(s.text, `${s.name} has an input field "${k}"`).not.toMatch(keyRe(k));
      }
    }
  });

  it("keeps the app settings to the known list", () => {
    const apps = sources.find((s) => s.name === "apps.ts")?.text ?? "";
    const block = (name: string) => {
      const start = apps.indexOf(`const ${name} =`);
      expect(start, `${name} not found`).toBeGreaterThan(-1);
      const end = apps.indexOf("\n\n", start);
      return apps.slice(start, end);
    };
    const keys = (b: string) =>
      [...b.matchAll(/^\s{2,4}([a-zA-Z]+)(?::|,$)/gm)].map((m) => m[1]).sort();
    expect(keys(block("createInput"))).toEqual(
      [
        "cpuMillis",
        "memoryMb",
        "name",
        "port",
        "productionBranch",
        "repoId",
        "rootDir",
        "slug",
      ].sort(),
    );
    expect(keys(block("patchInput"))).toEqual(
      [
        "cpuMillis",
        "healthPath",
        "healthTimeoutSeconds",
        "memoryMb",
        "port",
        "productionBranch",
        "readOnlyRootfs",
        // Shell text run in the app's own hardened twin, not a container option.
        "releaseCommand",
        "releaseTimeoutSeconds",
        "rollbackCommand",
        "rootDir",
      ].sort(),
    );
  });
});
