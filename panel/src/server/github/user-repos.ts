import { eq, inArray } from "drizzle-orm";
import { apps, db, githubInstallations, githubRepos } from "../db";
import { ApiError } from "../rules";

// Repos the signed-in user may connect to an app: what GitHub says the user
// can see through the App's installations, intersected with the repos Modulo's
// own App is installed on (github_repos, filled from installation events).
// The panel calls GitHub only as the user, never as the App.

const API = "https://api.github.com";
const MAX_PAGES = 10;
const CACHE_MS = 60_000;

export type ConnectableRepo = {
  repoId: number;
  fullName: string;
  private: boolean;
  defaultBranch: string;
  installationId: number;
  alreadyUsedBy: string[];
};

type Visible = { repoId: number; installationId: number; defaultBranch: string | null };

const cache = new Map<string, { at: number; visible: Visible[] }>();
export const clearRepoCache = () => cache.clear();

// GET one page; follow Link: rel="next" only while it stays on api.github.com,
// so the token can never be sent anywhere else.
async function getPaged(token: string, path: string, key: string): Promise<unknown[]> {
  const out: unknown[] = [];
  let url: string | null = `${API}${path}${path.includes("?") ? "&" : "?"}per_page=100`;
  for (let page = 0; url && page < MAX_PAGES; page++) {
    let res: Response;
    try {
      res = await fetch(url, {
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
    if (!res.ok) throw new ApiError(502, "github_unavailable");
    const body = (await res.json()) as Record<string, unknown>;
    const items = body[key];
    if (Array.isArray(items)) out.push(...items);
    const next = /<([^>]+)>;\s*rel="next"/.exec(res.headers.get("link") ?? "")?.[1];
    url = next?.startsWith(`${API}/`) ? next : null;
  }
  return out;
}

const num = (v: unknown): number | null =>
  typeof v === "number" && Number.isSafeInteger(v) ? v : null;
const idOf = (v: unknown): number | null =>
  v && typeof v === "object" ? num((v as { id?: unknown }).id) : null;

async function visibleToUser(userId: string, token: string, fresh: boolean): Promise<Visible[]> {
  const hit = cache.get(userId);
  if (!fresh && hit && Date.now() - hit.at < CACHE_MS) return hit.visible;

  const installations = (await getPaged(token, "/user/installations", "installations"))
    .map(idOf)
    .filter((id): id is number => id !== null);
  // Only installations modulo knows about, and not suspended ones.
  const known = installations.length
    ? await db()
        .select({
          id: githubInstallations.installationId,
          suspendedAt: githubInstallations.suspendedAt,
        })
        .from(githubInstallations)
        .where(inArray(githubInstallations.installationId, installations))
    : [];
  const usable = known.filter((i) => i.suspendedAt === null).map((i) => i.id);

  const visible: Visible[] = [];
  for (const installationId of usable) {
    const repos = await getPaged(
      token,
      `/user/installations/${installationId}/repositories`,
      "repositories",
    );
    for (const r of repos) {
      const repoId = idOf(r);
      if (repoId === null) continue;
      const branch = (r as { default_branch?: unknown }).default_branch;
      visible.push({
        repoId,
        installationId,
        defaultBranch: typeof branch === "string" && branch !== "" ? branch : null,
      });
    }
  }
  cache.set(userId, { at: Date.now(), visible });
  return visible;
}

export async function listConnectableRepos(
  userId: string,
  token: string,
  projectId: string,
  opts: { fresh?: boolean } = {},
): Promise<ConnectableRepo[]> {
  const visible = await visibleToUser(userId, token, opts.fresh ?? false);
  if (visible.length === 0) return [];
  const rows = await db()
    .select({
      repoId: githubRepos.repoId,
      fullName: githubRepos.fullName,
      private: githubRepos.private,
      defaultBranch: githubRepos.defaultBranch,
      installationId: githubRepos.installationId,
    })
    .from(githubRepos)
    .where(
      inArray(
        githubRepos.repoId,
        visible.map((v) => v.repoId),
      ),
    );
  // The repo must be visible to the user through the installation it is
  // recorded under.
  const ok = new Set(visible.map((v) => `${v.installationId}:${v.repoId}`));
  const rowsOk = rows.filter((r) => ok.has(`${r.installationId}:${r.repoId}`));
  if (rowsOk.length === 0) return [];

  // Installation events carry no default branch, so the stored value is a
  // placeholder. GitHub's value wins; refresh the row best-effort.
  const branchOf = new Map(visible.map((v) => [v.repoId, v.defaultBranch]));
  const mine = rowsOk.map((r) => {
    const gh = branchOf.get(r.repoId);
    if (!gh || gh === r.defaultBranch) return r;
    db()
      .update(githubRepos)
      .set({ defaultBranch: gh })
      .where(eq(githubRepos.repoId, r.repoId))
      .catch(() => {});
    return { ...r, defaultBranch: gh };
  });

  const used = await db()
    .select({ repoId: apps.repoId, slug: apps.slug })
    .from(apps)
    .where(eq(apps.projectId, projectId));
  return mine
    .map((r) => ({
      ...r,
      alreadyUsedBy: used.filter((u) => u.repoId === r.repoId).map((u) => u.slug),
    }))
    .sort((a, b) => a.fullName.localeCompare(b.fullName));
}
