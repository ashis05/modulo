import { z } from "zod";
import { candidates, decide, type Refusal, type Rule } from "./gate";
import { ROLES, type Role } from "./permissions";

// Pure business rules. No database here, so they are cheap to test; the
// routes read the facts (roles, owner count, access rules) and ask these.

// A domain error with a stable code. Thrown inside a transaction so the
// whole change rolls back; app.onError turns it into a JSON response.
export class ApiError extends Error {
  constructor(
    readonly status: 400 | 403 | 404 | 409 | 410 | 422 | 429 | 502 | 503,
    readonly code: string,
    readonly extra: Record<string, unknown> = {},
  ) {
    super(code);
  }
}

// ---- slugs -----------------------------------------------------------------

// Mirrors the CHECK on projects.slug: lowercase letters, digits, single
// hyphens inside, at most 40 characters.
export const SLUG_MAX = 40;
export const slugSchema = z
  .string()
  .max(SLUG_MAX)
  .regex(/^[a-z0-9]([a-z0-9-]*[a-z0-9])?$/)
  .refine((s) => !s.includes("--"), "no double hyphens");

// A suggestion from a project name ("My App!" -> "my-app"). May be empty
// or invalid (a name with no letters); callers validate the result.
export function slugify(name: string): string {
  return name
    .normalize("NFKD")
    .replace(/[̀-ͯ]/g, "")
    .toLowerCase()
    .replace(/[^a-z0-9]+/g, "-")
    .replace(/^-+|-+$/g, "")
    .slice(0, SLUG_MAX)
    .replace(/-+$/g, "");
}

// ---- owner invariants ------------------------------------------------------

export const roleSchema = z.enum(ROLES);

export type MemberChange = {
  actorId: string;
  actorIsPlatformAdmin: boolean;
  actorRole: Role | null;
  targetUserId: string;
  targetRole: Role;
  newRole: Role | null; // null: remove the member
  ownerCount: number; // owners in the project before the change
};

const rank = (r: Role) => ROLES.indexOf(r);

// The rules for changing or removing a member. Returns an error code, or
// null when the change is allowed. The caller has already passed
// requireCan("member.manage").
export function checkMemberChange(c: MemberChange): string | null {
  const actsAsOwner = c.actorIsPlatformAdmin || c.actorRole === "owner";
  // Only an owner can grant, take away or change the owner role.
  if ((c.newRole === "owner" || c.targetRole === "owner") && !actsAsOwner) return "owner_required";
  // Nobody raises their own role (a platform admin who isn't a member has no role to raise).
  if (c.newRole && c.targetUserId === c.actorId && rank(c.newRole) > rank(c.targetRole))
    return "cannot_raise_own_role";
  // A project always keeps at least one owner.
  if (c.targetRole === "owner" && c.newRole !== "owner" && c.ownerCount <= 1) return "last_owner";
  return null;
}

// Granting a role through an invite or a new membership.
export function checkGrant(
  actorRole: Role | null,
  actorIsPlatformAdmin: boolean,
  role: Role,
): string | null {
  if (role === "owner" && !(actorIsPlatformAdmin || actorRole === "owner")) return "owner_required";
  return null;
}

// ---- invites ---------------------------------------------------------------

export const loginSchema = z
  .string()
  .trim()
  .toLowerCase()
  .min(1)
  .max(39)
  .regex(/^[a-z0-9](?:[a-z0-9-]*[a-z0-9])?$/, "Not a GitHub login");

// Would the gate refuse this login? Used when the invitee has no user row
// yet, so only github_login rules can match (their emails are unknown):
// block wins; with no allow match the result is not_allowlisted.
export function inviteeRefusal(login: string, loginRules: readonly Rule[]): Refusal | null {
  const verdict = decide(candidates(login, []), loginRules);
  return verdict === "allowed" ? null : verdict;
}
