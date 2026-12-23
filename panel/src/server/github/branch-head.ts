import { ApiError } from "../rules";
import { isValidBranchName } from "./ref-name";

// The commit a branch points at, read with the signed-in user's token (the panel
// calls GitHub only as the user, never as the App; same as user-repos.ts). Used
// when a request has to name its commit at request time, so an approval is for
// that commit and not for whatever the branch is later.

const API = "https://api.github.com";
const FULL_NAME = /^[A-Za-z0-9._-]{1,100}\/[A-Za-z0-9._-]{1,100}$/;
const SHA = /^[0-9a-f]{40}$/;

export type BranchHead = { sha: string; message: string | null };

export async function resolveBranchHead(
  token: string,
  fullName: string,
  branch: string,
): Promise<BranchHead> {
  if (!FULL_NAME.test(fullName)) throw new ApiError(502, "github_unavailable");
  // Checked here as well as at the routes: a name stored before the check existed (or one
  // the database holds for another reason) must not reach the URL.
  if (!isValidBranchName(branch)) throw new ApiError(400, "invalid_branch");
  const ref = branch.split("/").map(encodeURIComponent).join("/");
  let res: Response;
  try {
    res = await fetch(`${API}/repos/${fullName}/commits/${ref}`, {
      headers: {
        authorization: `Bearer ${token}`,
        accept: "application/vnd.github+json",
        "x-github-api-version": "2022-11-28",
        "user-agent": "modulo-panel",
      },
      signal: AbortSignal.timeout(10_000),
    });
  } catch {
    throw new ApiError(502, "github_unavailable");
  }
  if (res.status === 401) throw new ApiError(409, "reauth_required");
  if (res.status === 404 || res.status === 422) throw new ApiError(400, "branch_not_found");
  if (!res.ok) throw new ApiError(502, "github_unavailable");
  const body = (await res.json().catch(() => null)) as {
    sha?: unknown;
    commit?: { message?: unknown };
  } | null;
  const sha = typeof body?.sha === "string" ? body.sha.toLowerCase() : "";
  if (!SHA.test(sha)) throw new ApiError(502, "github_unavailable");
  const message =
    typeof body?.commit?.message === "string" ? body.commit.message.slice(0, 500) : null;
  return { sha, message };
}
