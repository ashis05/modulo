import {
  HOSTNAME_REASONS,
  hostnameProblem,
  ROOT_DOMAIN,
  WILDCARD_MODE1,
} from "@shared/domain-copy";
import { isApex, isWildcard, normalize, validate } from "@shared/hostname";

export type DomainStatus = "pending" | "active" | "failed" | "removing";

export const STATUS_SHAPE: Record<DomainStatus, { cls: string; label: string }> = {
  pending: { cls: "building", label: "Waiting for DNS" },
  active: { cls: "ready", label: "Active" },
  failed: { cls: "failed", label: "Failed" },
  removing: { cls: "cancelled", label: "Removing" },
};

// A pending row with no records yet is one the agent hasn't reached.
export function statusFor(status: string, recordCount: number): { cls: string; label: string } {
  if (status === "pending" && recordCount === 0) return { cls: "queued", label: "Verifying" };
  return STATUS_SHAPE[status as DomainStatus] ?? { cls: "queued", label: status };
}

export const needsRecords = (status: string) => status === "pending" || status === "failed";

// Rows the screen keeps refetching for: the agent is still working on them.
export const isBusy = (status: string) => status === "pending" || status === "removing";

export type AddCheck = {
  // A normalized hostname that the API would accept, or null.
  hostname: string | null;
  // Why not, in words, once the user has typed something.
  problem: string | null;
  warnings: string[];
};

// Live feedback while the user types. Only advice: the API and the database
// decide for real.
export function checkHostname(
  typed: string,
  baseDomain: string,
  mode: "saas" | "account" = "saas",
): AddCheck {
  const warnings: string[] = [];
  if (typed.trim() === "") return { hostname: null, problem: null, warnings };
  const n = normalize(typed);
  if (!n.ok) return { hostname: null, problem: HOSTNAME_REASONS.invalid, warnings };
  // A connected Cloudflare account takes wildcards and root domains itself.
  if (mode === "saas") {
    if (isWildcard(n.value)) warnings.push(WILDCARD_MODE1);
    else if (isApex(n.value)) warnings.push(ROOT_DOMAIN);
  }
  const reason = validate(n.value, mode, baseDomain);
  // A wildcard is explained by its warning, not by an error under the field.
  if (reason && reason !== "wildcard_not_allowed") {
    return { hostname: null, problem: hostnameProblem(reason, baseDomain), warnings };
  }
  if (reason) return { hostname: null, problem: null, warnings };
  return { hostname: n.value, problem: null, warnings };
}
