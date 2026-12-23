import { z } from "zod";

// One validator for a git branch name, used by every route that takes a branch and by
// resolveBranchHead() itself (a bad name already stored in the database must fail
// cleanly too). It follows `git check-ref-format --branch` and is a little stricter:
//   - no empty segment (leading, trailing or doubled "/"), none starting with "." and
//     none ending in ".lock", so "." and ".." can never be a path segment
//   - no ".." anywhere, no "@{", not just "@", no trailing ".", no leading "-"
//   - no control characters, space, ~ ^ : ? * [ \ or DEL
// Real names such as feature/x, v1.2 and release-2026.1 pass.

export const BRANCH_MAX = 255;

// biome-ignore lint/suspicious/noControlCharactersInRegex: control characters are the point
const FORBIDDEN = /[\u0000-\u0020\u007f~^:?*[\\]/;

export function isValidBranchName(name: unknown): name is string {
  if (typeof name !== "string") return false;
  if (name.length === 0 || name.length > BRANCH_MAX) return false;
  if (name === "@" || name.startsWith("-") || name.endsWith(".")) return false;
  if (name.includes("..") || name.includes("@{")) return false;
  if (FORBIDDEN.test(name)) return false;
  for (const seg of name.split("/")) {
    if (seg === "" || seg.startsWith(".") || seg.endsWith(".lock")) return false;
  }
  return true;
}

// For zod inputs: trims like the old schema did, then validates.
export const branchSchema = z
  .string()
  .trim()
  .min(1)
  .max(BRANCH_MAX)
  .refine(isValidBranchName, "Not a valid branch name");
