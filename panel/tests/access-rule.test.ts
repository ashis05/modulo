import { ruleInput } from "@server/access";
import { describe, expect, it } from "vitest";

describe("ruleInput", () => {
  it("lowercases and trims", () => {
    const r = ruleInput.parse({ kind: "block", matchType: "github_login", value: " Bad-Actor " });
    expect(r.value).toBe("bad-actor");
  });
  it("checks the value against its type", () => {
    const bad = (matchType: string, value: string) =>
      ruleInput.safeParse({ kind: "allow", matchType, value }).success;
    expect(bad("email", "a@b.co")).toBe(true);
    expect(bad("email", "nope")).toBe(false);
    expect(bad("email_domain", "b.co")).toBe(true);
    expect(bad("email_domain", "a@b.co")).toBe(false);
    expect(bad("github_login", "a@b")).toBe(false);
  });
});

describe("ruleInput role", () => {
  const ok = (o: Record<string, unknown>) =>
    ruleInput.safeParse({ value: "octocat", matchType: "github_login", kind: "allow", ...o });
  it("defaults to member", () => {
    expect(ok({}).data?.role).toBe("member");
  });
  it("allows admin on an allow rule for a login or an email", () => {
    expect(ok({ role: "admin" }).success).toBe(true);
    expect(ok({ role: "admin", matchType: "email", value: "a@b.co" }).success).toBe(true);
  });
  it("refuses admin on a domain or a block rule", () => {
    expect(ok({ role: "admin", matchType: "email_domain", value: "b.co" }).success).toBe(false);
    expect(ok({ role: "admin", kind: "block" }).success).toBe(false);
    expect(ok({ role: "owner" }).success).toBe(false);
  });
});
