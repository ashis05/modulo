// Warnings and messages for custom domains, in one place so the Mode 1 form,
// the Mode 2 form and the errors say the same thing.

import type { HostnameReason } from "./hostname";

export const WILDCARD_MODE1 =
  "Wildcard domains need a connected Cloudflare account. Cloudflare for SaaS only offers them on its Enterprise plan.";

export const ROOT_DOMAIN =
  "This is a root domain. Many DNS providers can't put a CNAME on a root domain; use one that supports CNAME flattening or ALIAS records, or use www instead. Names like example.co.uk may be judged wrongly.";

export const ONE_APP_ONLY = "A domain can only belong to one app across all of modulo.";

// Never names the other app or project.
export const NAME_IN_USE = "This name is already used by another app.";

export const HOSTNAME_REASONS: Record<HostnameReason, string> = {
  invalid:
    "Enter a hostname such as www.example.com: letters, digits and hyphens, with no https://, port or path.",
  base_domain: "Names under {base} belong to modulo itself and can't be added as custom domains.",
  wildcard_not_allowed: WILDCARD_MODE1,
  too_long: "A hostname can be at most 253 characters.",
};

// The message for a refused hostname, with this instance's app domain filled in.
export function hostnameProblem(reason: HostnameReason, baseDomain: string): string {
  return HOSTNAME_REASONS[reason].replace("{base}", baseDomain);
}
