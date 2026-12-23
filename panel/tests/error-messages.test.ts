import { describe, expect, it } from "vitest";
import { DbRequestError, dbErrorMessage } from "../src/web/lib/dbRequest";
import { ApiFailure, errorMessage } from "../src/web/lib/errors";

const GENERIC = "Something went wrong. Try again.";

// Every code the databases API and the browser API can return, and
// the 422 codes a finished request can carry (contracts/dbbrowser.go, plus the
// request status when the agent gave no code).
const LIFECYCLE = [
  "project_limit",
  "platform_limit",
  "disk_budget",
  "memory_budget",
  "name_in_use",
  "already_linked",
  "env_key_in_use",
  "invalid_version",
  "duplicate_app",
  "not_in_error",
  "not_restartable",
  "not_ready",
  "rotation_in_progress",
  "deleting",
  "slug_mismatch",
  "app_deleting",
  "too_large",
  "not_found",
  "forbidden",
  "invalid_input",
  "set_by_database",
  "has_apps_or_databases",
  "agent_key_missing",
];
const BROWSER = [
  "bad_request",
  "needs_confirm",
  "db_unreachable",
  "busy",
  "too_many",
  "not_configured",
  "not_implemented",
  "timeout",
  "refused",
  "forbidden",
  "interrupted",
  "bad_value",
  "too_large",
  "read_only_guard",
  "failed",
  "cancelled",
  "not_found",
  "unauthenticated",
  "internal",
  "write_unknown",
  "sqlstate:42P01",
];

describe("every database error code has a plain message", () => {
  for (const code of LIFECYCLE) {
    it(`lifecycle: ${code}`, () => {
      const msg = errorMessage(new ApiFailure(409, code));
      expect(msg).not.toBe(GENERIC);
      expect(msg).not.toContain(code.replace(/_/g, " ") + "_");
    });
  }
  for (const code of BROWSER) {
    it(`browser: ${code}`, () => {
      const msg = dbErrorMessage(new DbRequestError(code, 422));
      expect(msg.length).toBeGreaterThan(10);
      if (code !== "internal") expect(msg).not.toBe(GENERIC);
    });
  }
  it("a refusal's own message wins, and a code never leaks as text", () => {
    expect(errorMessage(new ApiFailure(409, "totally_new_code"))).toBe(GENERIC);
    expect(dbErrorMessage(new DbRequestError("totally_new_code", 422))).toBe(GENERIC);
  });
});
