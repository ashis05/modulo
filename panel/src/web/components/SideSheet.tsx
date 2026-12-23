import { IconX } from "@tabler/icons-react";
import { Dialog as D } from "radix-ui";
import type { ReactNode } from "react";
import { ico } from "./ui";

// A sheet that slides in from the right edge (Vercel style), on Radix Dialog: focus trap, Esc and a
// backdrop click close it, focus goes back to the opener, and the title labels it. The header may be
// glass; the body that holds forms is opaque. It animates with transform and opacity only.
export function SideSheet({
  open,
  onOpenChange,
  title,
  description,
  children,
  footer,
}: {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  title: string;
  description?: ReactNode;
  children?: ReactNode;
  footer?: ReactNode;
}) {
  return (
    <D.Root open={open} onOpenChange={onOpenChange}>
      <D.Portal>
        <D.Overlay className="sheet-scrim" />
        <D.Content className="sheet" {...(description ? {} : { "aria-describedby": undefined })}>
          <header className="sheet-head">
            <div>
              <D.Title asChild>
                <h2>{title}</h2>
              </D.Title>
              {description ? (
                <D.Description asChild>
                  <p className="desc">{description}</p>
                </D.Description>
              ) : null}
            </div>
            <D.Close className="sheet-x" aria-label="Close">
              <IconX {...ico} aria-hidden="true" />
            </D.Close>
          </header>
          <div className="sheet-body">{children}</div>
          {footer ? <footer className="sheet-foot">{footer}</footer> : null}
        </D.Content>
      </D.Portal>
    </D.Root>
  );
}
