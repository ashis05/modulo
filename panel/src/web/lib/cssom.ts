// Sizes that come from data (a progress bar's width) are set on the element through the CSSOM
// from a ref callback, never as a style attribute: the CSP stays strict and the markup stays
// free of inline styles.
export const widthPct = (pct: number) => (el: HTMLElement | null) => {
  if (el) el.style.width = `${Math.max(0, Math.min(100, pct))}%`;
};
