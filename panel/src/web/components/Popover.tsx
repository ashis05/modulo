import { DropdownMenu } from "radix-ui";
import type { ComponentProps, ReactNode } from "react";
import { cx } from "./ui";

// The glass popover and menu: one surface, `.pop.glass-pop`, on the
// existing Radix DropdownMenu so focus, arrow keys and Escape stay Radix's. Only one is open
// at a time, so it is the third blurred layer at most (navbar, sidebar, popover).

export function MenuContent({
  children,
  align = "start",
  className,
  ...rest
}: { children: ReactNode } & Omit<ComponentProps<typeof DropdownMenu.Content>, "children">) {
  return (
    <DropdownMenu.Portal>
      <DropdownMenu.Content
        className={cx("menu pop glass-pop", className)}
        align={align}
        sideOffset={8}
        collisionPadding={8}
        {...rest}
      >
        {children}
      </DropdownMenu.Content>
    </DropdownMenu.Portal>
  );
}

export function MenuItem({
  current,
  className,
  ...rest
}: ComponentProps<typeof DropdownMenu.Item> & { current?: boolean }) {
  return (
    <DropdownMenu.Item
      className={cx("mi", current && "cur", className)}
      aria-current={current ? "true" : undefined}
      {...rest}
    />
  );
}

export const MenuLabel = ({ children }: { children: ReactNode }) => (
  <div className="ph-lbl label">{children}</div>
);
export const MenuSep = () => <DropdownMenu.Separator className="menu-sep" />;
