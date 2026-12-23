export const ROLES = ["viewer", "developer", "admin", "owner"] as const;
export type Role = (typeof ROLES)[number];

export const ROLE_BLURB: Record<Role, string> = {
  viewer: "See apps, deploys, logs and metrics",
  developer: "Deploy, roll back and edit env vars",
  admin: "Manage apps, domains and members",
  owner: "Everything, plus deleting the project",
};
