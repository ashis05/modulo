import { describe, expect, it } from "vitest";
import { keyProblem, parseDotenv } from "../src/web/lib/dotenv";

describe("parseDotenv", () => {
  it("reads KEY=VALUE lines, quotes, export, comments and CRLF", () => {
    const out = parseDotenv(
      ["# comment", "A=1", 'export B="two words"', "C='x # y'", "D=plain # note", "", "A=3"].join(
        "\r\n",
      ),
    );
    expect(Object.fromEntries(out.vars.map((v) => [v.key, v.value]))).toEqual({
      A: "3",
      B: "two words",
      C: "x # y",
      D: "plain",
    });
    expect(out.skipped).toEqual([]);
  });

  it("skips bad lines with a reason that has no value in it", () => {
    const out = parseDotenv("PORT=80\n1BAD=x\nnot a pair\nMODULO_X=y\nMODULO_X=y\nOK=fine");
    expect(out.vars).toEqual([{ key: "OK", value: "fine" }]);
    expect(out.skipped.map((s) => s.line)).toEqual([1, 2, 3, 4, 5]);
    expect(JSON.stringify(out.skipped)).not.toContain("fine");
  });

  it("keyProblem matches the API's rules", () => {
    expect(keyProblem("DATABASE_URL")).toBeNull();
    expect(keyProblem("HOSTNAME")).not.toBeNull();
    expect(keyProblem("MODULO_X")).not.toBeNull();
    expect(keyProblem("MODULO_X")).not.toBeNull();
    expect(keyProblem("x".repeat(129))).not.toBeNull();
  });
});
