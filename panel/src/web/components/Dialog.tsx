import { Dialog as D } from "radix-ui";
import type { ReactNode } from "react";

// Solid dialog (never glass: it carries destructive and secret flows). Radix handles focus trapping, Esc and returning focus.
export function Modal({
  open,
  onOpenChange,
  title,
  description,
  children,
  footer,
  wide,
}: {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  title: string;
  description?: ReactNode;
  children?: ReactNode;
  footer: ReactNode;
  wide?: boolean;
}) {
  return (
    <D.Root open={open} onOpenChange={onOpenChange}>
      <D.Portal>
        <D.Overlay className="scrim" />
        <D.Content
          className={wide ? "dialog wide" : "dialog"}
          {...(description ? {} : { "aria-describedby": undefined })}
        >
          <D.Title asChild>
            <h2>{title}</h2>
          </D.Title>
          {description ? (
            <D.Description asChild>
              <p className="desc">{description}</p>
            </D.Description>
          ) : null}
          {children}
          <div className="foot">{footer}</div>
        </D.Content>
      </D.Portal>
    </D.Root>
  );
}
