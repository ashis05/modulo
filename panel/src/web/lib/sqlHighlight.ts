// Syntax colours for the console editor. It returns tokens
// rather than an HTML string: the editor draws them as React text nodes, never
// as HTML, because the text is whatever the person typed. Nothing here parses SQL; it only
// decides colours, so a wrong guess is a wrong colour and never a wrong query.

export type SqlTok = { text: string; cls?: "cm" | "sq" | "k" | "fn" | "nn" };

const WORDS =
  "SELECT|FROM|LEFT|RIGHT|INNER|JOIN|ON|WHERE|GROUP BY|ORDER BY|LIMIT|AS|AND|OR|NOT|NULL|DESC|ASC|INSERT|INTO|VALUES|UPDATE|SET|DELETE|COUNT|IN|IS|LIKE|HAVING|DISTINCT";
const RE = new RegExp(
  `(--[^\\n]*)|('[^']*')|\\b(${WORDS})\\b|\\b(count|sum|avg|now|max|min)(?=\\()|\\b(\\d+)\\b`,
  "gi",
);

export function highlightSql(src: string): SqlTok[] {
  const out: SqlTok[] = [];
  let at = 0;
  for (const m of src.matchAll(RE)) {
    const i = m.index ?? 0;
    if (i > at) out.push({ text: src.slice(at, i) });
    const cls = m[1] ? "cm" : m[2] ? "sq" : m[3] ? "k" : m[4] ? "fn" : "nn";
    out.push({ text: m[0], cls });
    at = i + m[0].length;
  }
  if (at < src.length) out.push({ text: src.slice(at) });
  return out;
}

export const lineCount = (src: string) => src.split("\n").length;
