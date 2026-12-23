import { auditLog, db, memberships, projectInvites } from "@server/db";
import { ACTIONS, allowed, can, ROLES } from "@server/permissions";
import { and, eq } from "drizzle-orm";
import { describe, expect, it } from "vitest";
import { addRule, makeProject, makeUser, request, tag } from "./helpers";

const members = (slug: string) => `/api/projects/${slug}/members`;

describe("owner rules", () => {
  it("keeps at least one owner: the last owner can't leave or step down", async () => {
    const owner = await makeUser();
    const p = await makeProject([[owner, "owner"]]);

    const demote = await request(owner, "PATCH", `${members(p.slug)}/${owner.id}`, {
      role: "admin",
    });
    expect(demote.status).toBe(403);
    expect(demote.json.error).toBe("last_owner");

    const leave = await request(owner, "DELETE", `${members(p.slug)}/${owner.id}`);
    expect(leave.status).toBe(403);
    expect(leave.json.error).toBe("last_owner");

    // Nothing changed.
    const [row] = await db().select().from(memberships).where(eq(memberships.userId, owner.id));
    expect(row?.role).toBe("owner");
  });

  it("lets an owner step down once there is a second owner", async () => {
    const a = await makeUser();
    const b = await makeUser();
    const p = await makeProject([
      [a, "owner"],
      [b, "owner"],
    ]);
    const res = await request(a, "PATCH", `${members(p.slug)}/${a.id}`, { role: "admin" });
    expect(res.status).toBe(200);
    // Now b is the last owner.
    const again = await request(b, "DELETE", `${members(p.slug)}/${b.id}`);
    expect(again.json.error).toBe("last_owner");
  });

  it("lets only an owner grant or remove owner", async () => {
    const owner = await makeUser();
    const admin = await makeUser();
    const dev = await makeUser();
    const other = await makeUser();
    const p = await makeProject([
      [owner, "owner"],
      [admin, "admin"],
      [dev, "developer"],
      [other, "owner"],
    ]);

    const grant = await request(admin, "PATCH", `${members(p.slug)}/${dev.id}`, { role: "owner" });
    expect(grant.status).toBe(403);
    expect(grant.json.error).toBe("owner_required");

    const demote = await request(admin, "PATCH", `${members(p.slug)}/${other.id}`, {
      role: "viewer",
    });
    expect(demote.json.error).toBe("owner_required");

    const remove = await request(admin, "DELETE", `${members(p.slug)}/${other.id}`);
    expect(remove.json.error).toBe("owner_required");

    const invite = await request(admin, "POST", `/api/projects/${p.slug}/invites`, {
      login: `new-${tag()}`,
      role: "owner",
    });
    expect(invite.status).toBe(403);
    expect(invite.json.error).toBe("owner_required");

    // An owner can.
    const ok = await request(owner, "PATCH", `${members(p.slug)}/${dev.id}`, { role: "owner" });
    expect(ok.status).toBe(200);
    const gone = await request(owner, "DELETE", `${members(p.slug)}/${other.id}`);
    expect(gone.status).toBe(200);
    const audited = await db()
      .select()
      .from(auditLog)
      .where(and(eq(auditLog.projectId, p.id), eq(auditLog.action, "member.role_changed")));
    expect(audited).toHaveLength(1);
  });

  it("stops anyone raising their own role", async () => {
    // A platform admin who is also a developer here: allowed to manage, may
    // act as an owner, but still can't raise themselves.
    const pa = await makeUser({ admin: true });
    const owner = await makeUser();
    const p = await makeProject([
      [owner, "owner"],
      [pa, "developer"],
    ]);
    const res = await request(pa, "PATCH", `${members(p.slug)}/${pa.id}`, { role: "admin" });
    expect(res.status).toBe(403);
    expect(res.json.error).toBe("cannot_raise_own_role");
    // Lowering your own role is fine.
    const lower = await request(pa, "PATCH", `${members(p.slug)}/${pa.id}`, { role: "viewer" });
    expect(lower.status).toBe(200);
  });

  it("refuses an admin raising themselves to owner", async () => {
    const owner = await makeUser();
    const admin = await makeUser();
    const p = await makeProject([
      [owner, "owner"],
      [admin, "admin"],
    ]);
    const res = await request(admin, "PATCH", `${members(p.slug)}/${admin.id}`, { role: "owner" });
    expect(res.status).toBe(403);
    expect(["owner_required", "cannot_raise_own_role"]).toContain(res.json.error);
  });
});

describe("invites", () => {
  it("refuses a login that isn't allowlisted, with the reason", async () => {
    const owner = await makeUser();
    const p = await makeProject([[owner, "owner"]]);
    const res = await request(owner, "POST", `/api/projects/${p.slug}/invites`, {
      login: `stranger-${tag()}`,
      role: "viewer",
    });
    expect(res.status).toBe(409);
    expect(res.json).toEqual({ error: "invitee_refused", reason: "not_allowlisted" });
  });

  it("refuses a blocked login, for known and unknown users", async () => {
    const owner = await makeUser();
    const p = await makeProject([[owner, "owner"]]);

    const unknown = `blocked-${tag()}`;
    await addRule("allow", "github_login", unknown);
    await addRule("block", "github_login", unknown);
    const a = await request(owner, "POST", `/api/projects/${p.slug}/invites`, {
      login: unknown,
      role: "viewer",
    });
    expect(a.json).toEqual({ error: "invitee_refused", reason: "blocked" });

    const known = await makeUser({ emails: [`k@${tag()}.blocked`] });
    await addRule("block", "github_login", known.login.toLowerCase());
    const b = await request(owner, "POST", `/api/projects/${p.slug}/invites`, {
      login: known.login,
      role: "viewer",
    });
    expect(b.json).toEqual({ error: "invitee_refused", reason: "blocked" });

    const pending = await db()
      .select()
      .from(projectInvites)
      .where(eq(projectInvites.projectId, p.id));
    expect(pending).toHaveLength(0);
  });

  it("adds an existing allowed user straight away and records a pending invite otherwise", async () => {
    const owner = await makeUser();
    const p = await makeProject([[owner, "owner"]]);
    const existing = await makeUser();
    const added = await request(owner, "POST", `/api/projects/${p.slug}/invites`, {
      login: existing.login,
      role: "developer",
    });
    expect(added.status).toBe(201);
    expect(added.json.status).toBe("added");
    expect((await request(existing, "GET", `/api/projects/${p.slug}`)).json.role).toBe("developer");

    const login = `later-${tag()}`;
    await addRule("allow", "github_login", login);
    const pending = await request(owner, "POST", `/api/projects/${p.slug}/invites`, {
      login,
      role: "viewer",
    });
    expect(pending.json.status).toBe("pending");
    const dup = await request(owner, "POST", `/api/projects/${p.slug}/invites`, {
      login,
      role: "viewer",
    });
    expect(dup.json.error).toBe("already_invited");
  });
});

describe("can() against the database", () => {
  it("agrees with the table for every role and action", async () => {
    const byRole = await Promise.all(ROLES.map(async (r) => [r, await makeUser()] as const));
    const outsider = await makeUser();
    const pa = await makeUser({ admin: true });
    const p = await makeProject(byRole.map(([r, u]) => [u, r]));
    for (const [role, u] of byRole)
      for (const action of ACTIONS)
        expect(await can(db(), { id: u.id, isPlatformAdmin: false }, p.id, action)).toBe(
          allowed(role, false, action),
        );
    for (const action of ACTIONS) {
      expect(await can(db(), { id: outsider.id, isPlatformAdmin: false }, p.id, action)).toBe(
        false,
      );
      expect(await can(db(), { id: pa.id, isPlatformAdmin: true }, p.id, action)).toBe(true);
    }
  });
});
