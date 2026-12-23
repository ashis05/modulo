import { readFileSync } from "node:fs";
import { requestPlanHash } from "@server/deploy-gate";
import { describe, expect, it } from "vitest";

// The shared vector: the agent tests the same file (contracts/testdata).
const vector = JSON.parse(
  readFileSync(
    new URL("../../contracts/testdata/change_request_hash.json", import.meta.url),
    "utf8",
  ),
) as Array<{
  kind: "build" | "redeploy" | "rollback";
  project_id: string;
  app_id: string;
  commit_sha: string;
  source_deployment_id: string;
  hash: string;
}>;

describe("requestPlanHash", () => {
  it("matches the shared test vector", () => {
    expect(vector.length).toBeGreaterThan(3);
    for (const v of vector) {
      expect(
        requestPlanHash({
          kind: v.kind,
          projectId: v.project_id,
          appId: v.app_id,
          commitSha: v.commit_sha || null,
          sourceDeploymentId: v.source_deployment_id || null,
        }),
      ).toBe(v.hash);
    }
  });

  it("changes with every input", () => {
    const base = {
      kind: "build" as const,
      projectId: "p",
      appId: "a",
      commitSha: "c",
      sourceDeploymentId: null,
    };
    const h = requestPlanHash(base);
    expect(h).toMatch(/^[0-9a-f]{64}$/);
    expect(requestPlanHash({ ...base, kind: "redeploy" })).not.toBe(h);
    expect(requestPlanHash({ ...base, projectId: "q" })).not.toBe(h);
    expect(requestPlanHash({ ...base, appId: "b" })).not.toBe(h);
    expect(requestPlanHash({ ...base, commitSha: "d" })).not.toBe(h);
    expect(requestPlanHash({ ...base, sourceDeploymentId: "x" })).not.toBe(h);
  });
});
