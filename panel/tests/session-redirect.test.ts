import { ApiFailure } from "@web/lib/errors";
import {
  handleSessionError,
  markSessionEstablished,
  resetSessionForTests,
  sessionHref,
} from "@web/lib/session";
import { beforeEach, describe, expect, it, vi } from "vitest";

// Where a 401 sends the user.
describe("session redirects", () => {
  beforeEach(() => resetSessionForTests());

  it("a 401 from /api/me on first load goes to plain /signin", () => {
    const go = vi.fn();
    handleSessionError(new ApiFailure(401, "unauthenticated"), go);
    expect(go).toHaveBeenCalledWith("/signin");
    expect(sessionHref("/signin")).toBe("/signin");
  });

  it("a 401 after the session was seen working goes to /signin?reason=expired", () => {
    markSessionEstablished();
    const go = vi.fn();
    handleSessionError(new ApiFailure(401, "unauthenticated"), go);
    expect(go).toHaveBeenCalledWith("/signin", { reason: "expired" });
    expect(sessionHref("/signin", { reason: "expired" })).toBe("/signin?reason=expired");
  });

  it("the gate's refusal goes to /refused with its reason, expired or not", () => {
    markSessionEstablished();
    const go = vi.fn();
    handleSessionError(new ApiFailure(401, "refused", { reason: "blocked" }), go);
    expect(go).toHaveBeenCalledWith("/refused", { error: "blocked" });
    expect(sessionHref("/refused", { error: "blocked" })).toBe("/refused?error=blocked");
  });

  it("other errors do nothing", () => {
    markSessionEstablished();
    const go = vi.fn();
    handleSessionError(new ApiFailure(403, "forbidden"), go);
    handleSessionError(new Error("x"), go);
    expect(go).not.toHaveBeenCalled();
  });
});
