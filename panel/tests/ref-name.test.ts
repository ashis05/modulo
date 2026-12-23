import { describe, expect, it } from "vitest";
import { isValidBranchName } from "../src/server/github/ref-name";

describe("isValidBranchName", () => {
  it.each([
    "main",
    "feature/x",
    "v1.2",
    "release-2026.1",
    "user/feat_1/sub",
    "a.b",
    "ünï",
    "100%",
    "a#b",
    "x".repeat(255),
  ])("accepts %s", (n) => {
    expect(isValidBranchName(n)).toBe(true);
  });

  it.each([
    ["empty", ""],
    ["dot", "."],
    ["dotdot", ".."],
    ["dotdot segment", "a/../b"],
    ["leading dotdot", "../x"],
    ["trailing dotdot", "x/.."],
    ["dot segment", "a/./b"],
    ["hidden segment", "a/.hidden"],
    ["double dot inside", "a..b"],
    ["leading slash", "/a"],
    ["trailing slash", "a/"],
    ["empty segment", "a//b"],
    ["trailing dot", "a."],
    [".lock segment", "a.lock/b"],
    [".lock end", "a/b.lock"],
    ["leading dash", "-x"],
    ["at alone", "@"],
    ["reflog syntax", "a@{1}"],
    ["space", "a b"],
    ["tab", "a\tb"],
    ["newline", "a\nb"],
    ["NUL", "a\u0000b"],
    ["DEL", "a\u007fb"],
    ["tilde", "a~1"],
    ["caret", "a^"],
    ["colon", "a:b"],
    ["question", "a?b"],
    ["star", "a*"],
    ["bracket", "a[0]"],
    ["backslash", "a\\b"],
    ["too long", "x".repeat(256)],
  ])("rejects %s", (_n, v) => {
    expect(isValidBranchName(v)).toBe(false);
  });

  it("rejects things that are not strings", () => {
    expect(isValidBranchName(undefined)).toBe(false);
    expect(isValidBranchName(5)).toBe(false);
  });
});
