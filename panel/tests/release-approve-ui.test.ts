import { describe, expect, it } from "vitest";
import { approveOutcome, canApprove, outOfDateText } from "../src/web/lib/changes";
import { ApiFailure } from "../src/web/lib/errors";
import { runErrorText } from "../src/web/lib/releases";

describe("approving an undo or restore", () => {
  const base = { allowed: true, status: "pending", plan: [], choices: {} };
  it("needs the typed app name", () => {
    expect(canApprove({ ...base, needsName: "web", typedName: "" }).ok).toBe(false);
    expect(canApprove({ ...base, needsName: "web", typedName: "web" }).ok).toBe(true);
    expect(canApprove(base).ok).toBe(true);
  });
  it("words the expiry and the new agent codes", () => {
    expect(outOfDateText("expired")).toMatch(/24 hours/);
    expect(runErrorText("foreign_objects")).toMatch(/doesn't own/);
    expect(runErrorText("command_changed")).toMatch(/changed/);
    expect(runErrorText("db_locked")).toMatch(/locked/);
    expect(runErrorText("something_new")).toBe("It failed.");
  });
  it("maps the refusal codes", () => {
    const e = new ApiFailure(409, "snapshot_gone", { error: "snapshot_gone" });
    expect(approveOutcome(e).kind).toBe("error");
    expect(approveOutcome(e).kind === "error" && approveOutcome(e).message).toMatch(/snapshot/);
  });
});
