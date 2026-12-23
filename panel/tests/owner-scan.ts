import { existsSync, readdirSync, readFileSync, statSync } from "node:fs";
import { dirname, extname, join } from "node:path";
import { fileURLToPath } from "node:url";

// Words that belong to one installation (names, hosts) and must not appear in the
// web app, which gets hostnames and labels from GET /api/instance.
// The words are not kept in the repo: list them (one per line) in the gitignored
// file panel/tests/.owner-words, or in the OWNER_SCAN_WORDS environment variable
// (comma separated). With no words configured the check matches nothing.
const here = dirname(fileURLToPath(import.meta.url));
const local = join(here, ".owner-words");
const words = [
  ...(process.env.OWNER_SCAN_WORDS ?? "").split(","),
  ...(existsSync(local) ? readFileSync(local, "utf8").split("\n") : []),
]
  .map((w) => w.trim())
  .filter((w) => w !== "" && !w.startsWith("#"))
  .map((w) => w.replace(/[.*+?^${}()|[\]\\]/g, "\\$&"));
// An empty pattern would match everything; (?!) matches nothing.
export const OWNER = new RegExp(words.join("|") || "(?!)", "i");

const TEXT = new Set([
  ".ts",
  ".tsx",
  ".css",
  ".html",
  ".js",
  ".json",
  ".svg",
  ".txt",
  ".webmanifest",
  ".map",
]);

function files(dir: string): string[] {
  return readdirSync(dir).flatMap((n) => {
    const p = join(dir, n);
    return statSync(p).isDirectory() ? files(p) : [p];
  });
}

// Text files under `dir` that contain a configured word.
export function ownerOffenders(dir: string): string[] {
  return files(dir)
    .filter((f) => TEXT.has(extname(f)))
    .filter((f) => OWNER.test(readFileSync(f, "utf8")));
}

export const fileCount = (dir: string) => files(dir).length;
