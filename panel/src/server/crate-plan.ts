import type { PlanItem } from "../shared/contracts";

// How a change request's plan carries crates. The planner adds
// three item types next to database_create and database_link:
//   crate_create        the file declares a crate that does not exist yet
//   crate_link          the file links an app to a crate (and the prefix, in `message`)
//   crate_link_release  the file stops managing a link; the link stays
// Items name things (slugs, a size, a prefix) and never carry a key or a secret. The panel
// still rebuilds them from known fields before they reach a browser, so a plan written by
// any other code path can't smuggle an unknown field to the approval page.

export const CRATE_PLAN_TYPES = ["crate_create", "crate_link", "crate_link_release"] as const;
export type CratePlanType = (typeof CRATE_PLAN_TYPES)[number];

export type CratePlanItem = {
  type: CratePlanType;
  app?: string;
  crate?: string;
  quotaMb?: number;
  message?: string;
};

export const isCratePlanItem = (i: { type: string }): boolean =>
  (CRATE_PLAN_TYPES as readonly string[]).includes(i.type);

const text = (v: unknown, max: number): string | undefined =>
  typeof v === "string" && v.length > 0 ? v.slice(0, max) : undefined;

// Crate items are rebuilt from the known fields; every other item passes through unchanged.
export function presentPlan(plan: PlanItem[]): Array<PlanItem | CratePlanItem> {
  return plan.map((i) => {
    if (!isCratePlanItem(i)) return i;
    const raw = i as unknown as Record<string, unknown>;
    const quota = raw.quotaMb;
    const out: CratePlanItem = { type: i.type as CratePlanType };
    const app = text(raw.app, 64);
    const crate = text(raw.crate, 64);
    const message = text(raw.message, 400);
    if (app) out.app = app;
    if (crate) out.crate = crate;
    if (message) out.message = message;
    if (typeof quota === "number" && Number.isInteger(quota) && quota > 0) out.quotaMb = quota;
    return out;
  });
}

// Crates a plan would create, for the approval page's budget line.
export const plannedCrateCreates = (plan: readonly { type: string }[]): number =>
  plan.filter((i) => i.type === "crate_create").length;
