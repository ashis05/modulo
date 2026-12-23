import { candidates, decide, type Rule } from "@server/gate";
import { describe, expect, it } from "vitest";

const allow = (matchType: Rule["matchType"], value: string): Rule => ({
  kind: "allow",
  matchType,
  value,
});
const block = (matchType: Rule["matchType"], value: string): Rule => ({
  kind: "block",
  matchType,
  value,
});

describe("candidates", () => {
  it("lowercases the login, each email and each domain", () => {
    expect(candidates("Alice", ["Me@Example.COM"])).toEqual([
      { matchType: "github_login", value: "alice" },
      { matchType: "email", value: "me@example.com" },
      { matchType: "email_domain", value: "example.com" },
    ]);
  });

  it("works without a login and skips malformed emails' domains", () => {
    expect(candidates(null, ["broken@"])).toEqual([{ matchType: "email", value: "broken@" }]);
  });
});

describe("decide", () => {
  const me = candidates("Alice", ["alice@platform.test", "a@gmail.com"]);

  it("refuses when no rule matches", () => {
    expect(decide(me, [])).toBe("not_allowlisted");
    expect(decide(me, [allow("github_login", "someone-else")])).toBe("not_allowlisted");
  });

  it("allows on a login, an email or a domain", () => {
    expect(decide(me, [allow("github_login", "alice")])).toBe("allowed");
    expect(decide(me, [allow("email", "a@gmail.com")])).toBe("allowed");
    expect(decide(me, [allow("email_domain", "platform.test")])).toBe("allowed");
  });

  it("ignores letter case in rule values", () => {
    expect(decide(me, [allow("github_login", "ALICE")])).toBe("allowed");
  });

  it("lets a block beat an allow, whatever matched", () => {
    expect(decide(me, [allow("github_login", "alice"), block("email_domain", "gmail.com")])).toBe(
      "blocked",
    );
    expect(
      decide(me, [block("email", "alice@platform.test"), allow("email_domain", "platform.test")]),
    ).toBe("blocked");
  });

  it("does not match across types", () => {
    // A login rule with an email's value must not match the email.
    expect(decide(me, [allow("github_login", "a@gmail.com")])).toBe("not_allowlisted");
    // A domain rule doesn't match a subdomain.
    expect(
      decide(candidates(null, ["x@mail.platform.test"]), [allow("email_domain", "platform.test")]),
    ).toBe("not_allowlisted");
  });
});
