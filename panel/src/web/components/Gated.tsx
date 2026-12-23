import { Tooltip } from "radix-ui";
import type { ReactNode } from "react";

// A control the API would refuse is shown disabled, with the reason on hover
// and focus. The wrapper span is the focus target: a disabled button gets no
// pointer or focus events of its own.
export function Gated({
  allowed,
  needs,
  children,
}: {
  allowed: boolean;
  needs?: string;
  children: ReactNode;
}) {
  if (allowed) return <>{children}</>;
  return (
    <Tooltip.Root>
      <Tooltip.Trigger asChild>
        <span
          className="gated"
          // biome-ignore lint/a11y/noNoninteractiveTabindex: focus target for the tooltip
          tabIndex={0}
          style={{ display: "inline-flex" }}
        >
          {children}
        </span>
      </Tooltip.Trigger>
      <Tooltip.Portal>
        <Tooltip.Content className="tip" sideOffset={6}>
          {needs ? `Needs the ${needs} role` : "You can't do this"}
        </Tooltip.Content>
      </Tooltip.Portal>
    </Tooltip.Root>
  );
}
