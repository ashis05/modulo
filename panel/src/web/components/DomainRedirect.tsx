import { IconStar } from "@tabler/icons-react";
import { Gated } from "./Gated";
import { Btn, ico } from "./ui";

// The one line that explains the feature. Shown under the toggle.
export const REDIRECT_EXPLAINER =
  "Visitors to the default address are sent to your primary domain with a permanent redirect.";

// Only a verified (active) name can be the primary one. A wildcard cannot.
export function canBePrimary(d: { status: string; hostname: string }): boolean {
  return d.status === "active" && !d.hostname.startsWith("*.");
}

export function PrimaryBadge() {
  return <span className="ap-chip on">Primary</span>;
}

// The row action: "Make primary" on a verified domain, "Remove primary" on the
// primary one, nothing on a name that is still waiting for verification.
export function PrimaryAction({
  domain,
  canManage,
  needs,
  busy,
  onMake,
  onClear,
}: {
  domain: { hostname: string; status: string; isPrimary: boolean };
  canManage: boolean;
  needs?: string;
  busy?: boolean;
  onMake?: () => void;
  onClear?: () => void;
}) {
  if (domain.isPrimary) {
    return (
      <Gated allowed={canManage} needs={needs}>
        <Btn
          kind="ghost"
          size="sm"
          disabled={!canManage || busy}
          aria-label={`Stop ${domain.hostname} being the primary domain`}
          onClick={onClear}
        >
          Remove primary
        </Btn>
      </Gated>
    );
  }
  if (!canBePrimary(domain)) return null;
  return (
    <Gated allowed={canManage} needs={needs}>
      <Btn
        kind="ghost"
        size="sm"
        icon={<IconStar {...ico} />}
        disabled={!canManage || busy}
        aria-label={`Make ${domain.hostname} the primary domain`}
        onClick={onMake}
      >
        Make primary
      </Btn>
    </Gated>
  );
}

// The switch for redirecting the default address (the app's address on this
// instance) to the primary domain. It only
// shows once a primary domain exists, since with none there is nothing to
// redirect to.
export function DomainRedirect({
  defaultHostname,
  primaryHostname,
  enabled,
  canManage,
  needs,
  busy,
  onToggle,
}: {
  defaultHostname: string;
  primaryHostname: string | null;
  enabled: boolean;
  canManage: boolean;
  needs?: string;
  busy?: boolean;
  onToggle?: (enabled: boolean) => void;
}) {
  if (!primaryHostname) {
    return (
      <p className="ap-note" data-testid="redirect-hint">
        Make a verified domain primary to send visitors of {defaultHostname} to it.
      </p>
    );
  }
  return (
    <div className="ap-after-card" data-testid="redirect">
      <Gated allowed={canManage} needs={needs}>
        <label className="ap-radio">
          <input
            type="checkbox"
            checked={enabled}
            disabled={!canManage || busy}
            onChange={(e) => onToggle?.(e.target.checked)}
          />{" "}
          Redirect <span className="ap-mono">{defaultHostname}</span> to the primary domain
        </label>
      </Gated>
      <p className="ap-note">
        {REDIRECT_EXPLAINER} Primary: <span className="ap-mono">{primaryHostname}</span>.
      </p>
    </div>
  );
}
