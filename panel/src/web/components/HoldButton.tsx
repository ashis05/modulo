import { type ReactNode, useCallback, useEffect, useRef, useState } from "react";
import { cx } from "./ui";

// Press and hold to confirm. The fill runs for 1.1 s; under reduced motion there is no
// fill and 250 ms is enough. Keyboard: hold Space or Enter. Releasing, leaving or losing focus
// cancels. The hold never replaces a server-side confirmation (a typed name, a role check).

export const HOLD_MS = 1100;
export const HOLD_MS_REDUCED = 250;
export const holdMs = (reducedMotion: boolean) => (reducedMotion ? HOLD_MS_REDUCED : HOLD_MS);

const prefersReduced = () =>
  typeof matchMedia === "function" && matchMedia("(prefers-reduced-motion: reduce)").matches;

export function HoldButton({
  children,
  onConfirm,
  disabled,
  className,
  hint = "Press and hold to confirm",
}: {
  children?: ReactNode;
  onConfirm: () => void;
  disabled?: boolean;
  className?: string;
  hint?: string;
}) {
  const [holding, setHolding] = useState(false);
  const timer = useRef<ReturnType<typeof setTimeout> | null>(null);
  const done = useRef(onConfirm);
  done.current = onConfirm;

  const stop = useCallback(() => {
    if (timer.current) clearTimeout(timer.current);
    timer.current = null;
    setHolding(false);
  }, []);
  const start = useCallback(() => {
    if (timer.current || disabled) return;
    setHolding(true);
    timer.current = setTimeout(() => {
      timer.current = null;
      setHolding(false);
      done.current();
    }, holdMs(prefersReduced()));
  }, [disabled]);
  useEffect(() => stop, [stop]);

  return (
    <button
      type="button"
      className={cx("btn", "hold", holding && "holding", className)}
      disabled={disabled}
      title={hint}
      aria-description={hint}
      onPointerDown={(e) => {
        e.preventDefault();
        start();
      }}
      onPointerUp={stop}
      onPointerLeave={stop}
      onPointerCancel={stop}
      onBlur={stop}
      onKeyDown={(e) => {
        if ((e.key === " " || e.key === "Enter") && !e.repeat) {
          e.preventDefault();
          start();
        }
      }}
      onKeyUp={stop}
    >
      <i aria-hidden="true" />
      <span>{children}</span>
    </button>
  );
}
