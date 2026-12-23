import { IconAlertTriangle, IconLock } from "@tabler/icons-react";
import { Gated } from "./Gated";
import { Banner, Btn, ico } from "./ui";

// The "Allow writes" switch. Admin only (through Gated). Its state is plain
// component state in the page, so it is off on every page load. While it is on,
// the page shows a red banner.
export function WriteToggle({
  on,
  onChange,
  allowed,
  guard,
}: {
  on: boolean;
  onChange: (on: boolean) => void;
  allowed: boolean;
  guard?: boolean;
}) {
  const locked = !allowed || !!guard;
  const active = on && !locked;
  const sw = (
    <button
      type="button"
      role="switch"
      aria-checked={active}
      aria-label="Allow writes"
      disabled={locked}
      className={`toggle${active ? " on" : ""}`}
      onClick={() => onChange(!on)}
    />
  );
  return (
    <div className={`wsw${locked ? " locked" : ""}`}>
      <Gated allowed={allowed} needs="admin">
        {sw}
      </Gated>
      <span>Allow writes</span>
      {locked && <IconLock {...ico} />}
      {guard && allowed && (
        <span className="sm">Blocked: this database is at 120% of its quota</span>
      )}
      {!allowed && <span className="sm">Needs the admin role</span>}
    </div>
  );
}

export function WritesOnBanner({ onTurnOff, what }: { onTurnOff: () => void; what: string }) {
  return (
    <Banner
      tone="bad"
      icon={<IconAlertTriangle {...ico} />}
      acts={
        <Btn size="sm" onClick={onTurnOff}>
          Turn off
        </Btn>
      }
    >
      <b>Writes are on for this page.</b> {what} They turn off again when you leave. There is no
      backup.
    </Banner>
  );
}
