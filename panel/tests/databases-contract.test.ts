import { readFileSync } from "node:fs";
import { fileURLToPath } from "node:url";
import { describe, expect, it } from "vitest";
import { KINDS, ROTATION_MARKER } from "../src/server/routes/databases";

// The offered versions and defaults are written twice (contracts/databases.go
// and the panel); this fails if they drift.
const go = readFileSync(
  fileURLToPath(new URL("../../contracts/databases.go", import.meta.url)),
  "utf8",
);

const list = (name: string) => {
  const m = go.match(new RegExp(`${name}\\s*=\\s*\\[\\]string\\{([^}]*)\\}`));
  return [...(m?.[1] ?? "").matchAll(/"([^"]+)"/g)].map((x) => x[1]);
};
const num = (name: string, field: string) => {
  const m = go.match(new RegExp(`${name}\\s*=\\s*DatabaseDefaults\\{([^}]*)\\}`));
  const f = (m?.[1] ?? "").match(new RegExp(`${field}:\\s*(\\d+)`));
  return Number(f?.[1]);
};

describe("databases route constants match contracts/databases.go", () => {
  it("versions", () => {
    expect([...KINDS.postgres.versions]).toEqual(list("PostgresVersions"));
    expect([...KINDS.redis.versions]).toEqual(list("RedisVersions"));
  });
  it("defaults", () => {
    for (const [kind, name] of [
      ["postgres", "PostgresDefaults"],
      ["redis", "RedisDefaults"],
    ] as const) {
      expect(KINDS[kind].memoryMb).toBe(num(name, "MemoryMB"));
      expect(KINDS[kind].cpuMillis).toBe(num(name, "CPUMillis"));
      expect(KINDS[kind].diskQuotaMb).toBe(num(name, "DiskQuotaMB"));
    }
  });
});

describe("the rotation marker matches the agent's", () => {
  it("is the same text", () => {
    const rotate = readFileSync(
      fileURLToPath(new URL("../../agent/internal/dbmgr/rotate.go", import.meta.url)),
      "utf8",
    );
    const m = rotate.match(/const RotationMarker = "([^"]+)"/);
    expect(ROTATION_MARKER).toBe(m?.[1]);
  });
});
