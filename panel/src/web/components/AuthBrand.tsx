import { ENSO_RING, WORD_ENSO, WORD_LETTERS, WORD_VIEWBOX } from "../lib/brandArt";
// The sign-in lockup: large mark, wordmark, and the GitHub glyph. Paths are the brand files in
// design/brand/modulo/final (mark.svg, wordmark.svg); the ring takes the ink colour from the
// parent, the slash is always --brand-cut. The ring/cut classes let auth.css animate them.

export function AuthMark() {
  return (
    <svg className="si-mark" viewBox="0 0 64 64" fill="none" aria-hidden="true">
      <g className="enso-ring">
        <path d={ENSO_RING} fill="currentColor" />
      </g>
      <path
        className="enso-cut"
        d="M17 59L44 5"
        stroke="var(--brand-cut)"
        strokeWidth="5.2"
        strokeLinecap="round"
      />
    </svg>
  );
}

// The wordmark: "modul" and the first "o" as letters, then the ensō cut as the last "o"
// (design/brand/modulo/final/wordmark.svg). Ink colour from the parent; the slash is --brand-cut.
// Used by the navbar and the sign-in page.
export function Wordtype({ className }: { className: string }) {
  return (
    <svg className={className} viewBox={WORD_VIEWBOX} fill="none" role="img" aria-label="modulo">
      <title>modulo</title>
      <path d={WORD_LETTERS} fill="currentColor" />
      <g transform={`translate(${WORD_ENSO.x} ${WORD_ENSO.y}) scale(${WORD_ENSO.scale})`}>
        <path d={ENSO_RING} fill="currentColor" />
        <path d="M17 59L44 5" stroke="var(--brand-cut)" strokeWidth="5.2" strokeLinecap="round" />
      </g>
    </svg>
  );
}

export function AuthWordmark() {
  return <Wordtype className="si-word" />;
}

export function GithubGlyph() {
  return (
    <svg className="gh" viewBox="0 0 16 16" aria-hidden="true">
      <path
        fill="currentColor"
        d="M8 0C3.58 0 0 3.58 0 8c0 3.54 2.29 6.53 5.47 7.59.4.07.55-.17.55-.38 0-.19-.01-.82-.01-1.49-2.01.37-2.53-.49-2.69-.94-.09-.23-.48-.94-.82-1.13-.28-.15-.68-.52-.01-.53.63-.01 1.08.58 1.23.82.72 1.21 1.87.87 2.33.66.07-.52.28-.87.51-1.07-1.78-.2-3.64-.89-3.64-3.95 0-.87.31-1.59.82-2.15-.08-.2-.36-1.02.08-2.12 0 0 .67-.21 2.2.82.64-.18 1.32-.27 2-.27.68 0 1.36.09 2 .27 1.53-1.04 2.2-.82 2.2-.82.44 1.1.16 1.92.08 2.12.51.56.82 1.27.82 2.15 0 3.07-1.87 3.75-3.65 3.95.29.25.54.73.54 1.48 0 1.07-.01 1.93-.01 2.2 0 .21.15.46.55.38A8.013 8.013 0 0016 8c0-4.42-3.58-8-8-8z"
      />
    </svg>
  );
}

// The shared frame of the three sign-in states: brand, tagline, card slot, footer line.
export function AuthFrame({
  children,
  role,
  labelledBy,
}: {
  children: React.ReactNode;
  role?: "alert" | "status";
  labelledBy: string;
}) {
  return (
    <div className="si">
      <div className="si-brand">
        <AuthMark />
        <AuthWordmark />
      </div>
      <p className="si-tag">The self-hosted platform you can safely share.</p>
      <section className="si-card glass-pop" aria-labelledby={labelledBy} role={role}>
        {children}
      </section>
      <div className="si-foot mono">self-hosted · invite-only</div>
    </div>
  );
}
