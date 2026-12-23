// Set CSS values from code without a style="" attribute (the CSP forbids those): a ref callback
// that writes through the CSSOM. React calls it again on every render, so values stay current.
export const cssRef =
  (props: Record<string, string | number>) => (el: HTMLElement | SVGElement | null) => {
    if (!el) return;
    for (const [k, v] of Object.entries(props)) el.style.setProperty(k, String(v));
  };
