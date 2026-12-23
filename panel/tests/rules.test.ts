import { ROLES, type Role } from "@server/permissions";
import {
  checkGrant,
  checkMemberChange,
  inviteeRefusal,
  loginSchema,
  type MemberChange,
  slugify,
  slugSchema,
} from "@server/rules";
import { describe, expect, it } from "vitest";

const base: MemberChange = {
  actorId: "a",
  actorIsPlatformAdmin: false,
  actorRole: "admin",
  targetUserId: "t",
  targetRole: "developer",
  newRole: "viewer",
  ownerCount: 1,
};
const change = (o: Partial<MemberChange>) => checkMemberChange({ ...base, ...o });

describe("owner invariants", () => {
  it("allows an admin to change a developer", () => {
    expect(change({})).toBeNull();
    expect(change({ newRole: null })).toBeNull();
  });

  it("keeps at least one owner", () => {
    const owner = { actorRole: "owner" as Role, targetRole: "owner" as Role, ownerCount: 1 };
    expect(change({ ...owner, newRole: "admin" })).toBe("last_owner");
    expect(change({ ...owner, newRole: null })).toBe("last_owner");
    expect(change({ ...owner, ownerCount: 2, newRole: "admin" })).toBeNull();
    expect(change({ ...owner, ownerCount: 2, newRole: null })).toBeNull();
  });

  it("applies to a platform admin too", () => {
    expect(
      change({
        actorIsPlatformAdmin: true,
        actorRole: null,
        targetRole: "owner",
        newRole: null,
        ownerCount: 1,
      }),
    ).toBe("last_owner");
  });

  it("lets only an owner grant, change or remove the owner role", () => {
    expect(change({ newRole: "owner" })).toBe("owner_required");
    expect(change({ targetRole: "owner", newRole: "admin", ownerCount: 2 })).toBe("owner_required");
    expect(change({ targetRole: "owner", newRole: null, ownerCount: 2 })).toBe("owner_required");
    expect(change({ actorRole: "owner", newRole: "owner" })).toBeNull();
    expect(change({ actorIsPlatformAdmin: true, actorRole: null, newRole: "owner" })).toBeNull();
  });

  it("stops anyone raising their own role", () => {
    for (const role of ["viewer", "developer", "admin"] as const) {
      const higher = ROLES[ROLES.indexOf(role) + 1];
      if (!higher || higher === "owner") continue;
      expect(change({ targetUserId: "a", targetRole: role, newRole: higher })).toBe(
        "cannot_raise_own_role",
      );
    }
    // An admin promoting themselves to owner is caught by the owner rule.
    expect(change({ targetUserId: "a", targetRole: "admin", newRole: "owner" })).toBe(
      "owner_required",
    );
    // Lowering your own role, or leaving, is fine.
    expect(change({ targetUserId: "a", targetRole: "admin", newRole: "viewer" })).toBeNull();
    expect(change({ targetUserId: "a", targetRole: "admin", newRole: null })).toBeNull();
  });

  it("only an owner can hand out owner through an invite", () => {
    expect(checkGrant("admin", false, "owner")).toBe("owner_required");
    expect(checkGrant("owner", false, "owner")).toBeNull();
    expect(checkGrant(null, true, "owner")).toBeNull();
    expect(checkGrant("admin", false, "admin")).toBeNull();
  });
});

describe("inviteeRefusal (no user row yet)", () => {
  const rule = (kind: "allow" | "block", value: string) => ({
    kind,
    matchType: "github_login" as const,
    value,
  });
  it("allows a login with an allow rule", () => {
    expect(inviteeRefusal("Carol", [rule("allow", "carol")])).toBeNull();
  });
  it("blocks win over allow", () => {
    expect(inviteeRefusal("carol", [rule("allow", "carol"), rule("block", "carol")])).toBe(
      "blocked",
    );
  });
  it("refuses a login with no allow match", () => {
    expect(inviteeRefusal("stranger", [rule("allow", "carol")])).toBe("not_allowlisted");
    expect(inviteeRefusal("stranger", [])).toBe("not_allowlisted");
  });
});

describe("slugs", () => {
  it("accepts what the CHECK accepts", () => {
    for (const s of ["a", "my-app", "app2", "a-b-c", "x".repeat(40)])
      expect(slugSchema.safeParse(s).success).toBe(true);
  });
  it("rejects what the CHECK rejects", () => {
    for (const s of ["", "-a", "a-", "a--b", "A", "a_b", "a b", "x".repeat(41), "é"])
      expect(slugSchema.safeParse(s).success).toBe(false);
  });
  it("slugify produces valid slugs from names", () => {
    expect(slugify("My App!")).toBe("my-app");
    expect(slugify("  Café  Déjà vu ")).toBe("cafe-deja-vu");
    expect(slugSchema.safeParse(slugify(`${"x".repeat(60)}-y`)).success).toBe(true);
    expect(slugSchema.safeParse(slugify("!!!")).success).toBe(false);
  });
});

describe("loginSchema", () => {
  it("lowercases and validates", () => {
    expect(loginSchema.parse(" Alice ")).toBe("alice");
    expect(loginSchema.safeParse("a b").success).toBe(false);
    expect(loginSchema.safeParse("-a").success).toBe(false);
    expect(loginSchema.safeParse("a@b").success).toBe(false);
  });
});
