// A port of the agent's SQL lexer, splitter and confirm classifier
// (agent/internal/dbq/classify.go and split.go). The agent is authoritative: it
// refuses a run that needs the typed database name when it was not typed. This
// port only decides what the console asks for, and what the panel records in the
// audit log. panel/tests/db-browser-ui.test.ts checks both against the shared
// tables in agent/internal/dbq/testdata/{classify,split}_cases.json.
//
// Not a SQL parser and never a security barrier: the read-only transaction and
// the database roles are. It errs toward asking.

export const MAX_STATEMENTS = 50;

export type Tok = {
  kind: "w" | "q" | "n" | "p"; // word, quoted, number, punctuation
  text: string; // words and numbers upper-cased; punctuation as is
  depth: number;
  start: number;
  end: number;
};

const isWordStart = (c: string) => /[A-Za-z_]/.test(c) || c > "\u007f";
const isWordByte = (c: string) => isWordStart(c) || /[0-9$]/.test(c);
const isDigit = (c: string) => c >= "0" && c <= "9";

function skipQuoted(s: string, start: number, q: string, backslash: boolean): number {
  let i = start + 1;
  while (i < s.length) {
    if (backslash && s[i] === "\\") i += 2;
    else if (s[i] === q) {
      if (s[i + 1] === q) i += 2;
      else return i + 1;
    } else i++;
  }
  return s.length;
}

function skipBlockComment(s: string, start: number): number {
  let i = start;
  let depth = 0;
  while (i < s.length) {
    if (s[i] === "/" && s[i + 1] === "*") {
      depth++;
      i += 2;
    } else if (s[i] === "*" && s[i + 1] === "/") {
      depth--;
      i += 2;
      if (depth === 0) return i;
    } else i++;
  }
  return i;
}

// The index after a $tag$ ... $tag$ quote, or null when `$` does not start one.
function skipDollar(s: string, i: number): number | null {
  let j = i + 1;
  while (j < s.length) {
    const c = s[j] as string;
    if (/[A-Za-z_]/.test(c) || c > "\u007f" || (j > i + 1 && isDigit(c))) j++;
    else break;
  }
  if (j >= s.length || s[j] !== "$") return null;
  const tag = s.slice(i, j + 1);
  const k = s.indexOf(tag, j + 1);
  return k >= 0 ? k + tag.length : s.length;
}

export function lex(sql: string): Tok[] {
  const out: Tok[] = [];
  let depth = 0;
  let i = 0;
  const n = sql.length;
  const add = (kind: Tok["kind"], text: string, d: number, start: number, end: number) =>
    out.push({ kind, text, depth: d, start, end });
  while (i < n) {
    const ch = sql[i] as string;
    if (" \t\n\r\f\v".includes(ch)) {
      i++;
    } else if (ch === "-" && sql[i + 1] === "-") {
      while (i < n && sql[i] !== "\n" && sql[i] !== "\r") i++; // Postgres ends it at either
    } else if (ch === "/" && sql[i + 1] === "*") {
      i = skipBlockComment(sql, i);
    } else if (ch === "'") {
      const prev = sql[i - 1];
      const esc =
        i > 0 && (prev === "E" || prev === "e") && (i < 2 || !isWordByte(sql[i - 2] as string));
      const j = skipQuoted(sql, i, "'", esc);
      add("q", "'", depth, i, j);
      i = j;
    } else if (ch === '"') {
      const j = skipQuoted(sql, i, '"', false);
      add("q", '"', depth, i, j);
      i = j;
    } else if (ch === "$") {
      const end = skipDollar(sql, i);
      if (end !== null) {
        add("q", "$", depth, i, end);
        i = end;
      } else {
        add("p", "$", depth, i, i + 1);
        i++;
      }
    } else if (ch === "(") {
      add("p", "(", depth, i, i + 1);
      depth++;
      i++;
    } else if (ch === ")") {
      if (depth > 0) depth--;
      add("p", ")", depth, i, i + 1);
      i++;
    } else if (isWordStart(ch) || isDigit(ch)) {
      let j = i + 1;
      while (j < n && isWordByte(sql[j] as string)) j++;
      add(isDigit(ch) ? "n" : "w", sql.slice(i, j).toUpperCase(), depth, i, j);
      i = j;
    } else {
      add("p", ch, depth, i, i + 1);
      i++;
    }
  }
  return out;
}

const WRITE_VERBS = new Set([
  "INSERT",
  "UPDATE",
  "DELETE",
  "MERGE",
  "TRUNCATE",
  "DROP",
  "ALTER",
  "CREATE",
  "GRANT",
  "REVOKE",
  "COPY",
  "VACUUM",
  "REINDEX",
  "CLUSTER",
  "REFRESH",
  "LOCK",
  "COMMENT",
  "DISCARD",
  "REASSIGN",
  "SECURITY",
  "IMPORT",
  "ANALYZE",
]);
const READ_VERBS = new Set(["SELECT", "WITH", "VALUES", "TABLE", "SHOW", "EXPLAIN"]);
const REMOVE_WORDS = new Set(["DELETE", "UPDATE", "MERGE", "DROP", "TRUNCATE"]);

export type AgentClass = {
  verb: string;
  multi: boolean;
  write: boolean;
  hasWhere: boolean;
  destructive: boolean; // the run needs the typed database name
};

function hasBareRemoveWord(ts: Tok[]): boolean {
  const isWord = (i: number, w: string) =>
    i >= 0 && (ts[i] as Tok).kind === "w" && (ts[i] as Tok).text === w;
  let first = true;
  for (const [i, t] of ts.entries()) {
    if (t.kind !== "w") continue;
    if (first) {
      first = false;
      continue;
    }
    if (!REMOVE_WORDS.has(t.text)) continue;
    let ok = false;
    if (t.text === "DELETE") ok = isWord(i - 1, "ON");
    else if (t.text === "UPDATE") {
      ok =
        isWord(i - 1, "ON") ||
        isWord(i - 1, "DO") ||
        isWord(i - 1, "FOR") ||
        (isWord(i - 1, "KEY") && isWord(i - 2, "NO") && isWord(i - 3, "FOR"));
    }
    if (!ok) return true;
  }
  return false;
}

function alterOnlyAdds(ts: Tok[]): boolean {
  let i = 0;
  while (i < ts.length && (ts[i] as Tok).kind !== "w") i++;
  if (
    i + 1 >= ts.length ||
    (ts[i] as Tok).text !== "ALTER" ||
    (ts[i + 1] as Tok).text !== "TABLE"
  ) {
    return false;
  }
  i += 2;
  if (i + 1 < ts.length && (ts[i] as Tok).text === "IF" && (ts[i + 1] as Tok).text === "EXISTS") {
    i += 2;
  }
  if (i < ts.length && (ts[i] as Tok).kind === "w" && (ts[i] as Tok).text === "ONLY") i++;
  if (i >= ts.length || ((ts[i] as Tok).kind !== "w" && (ts[i] as Tok).kind !== "q")) return false;
  i++;
  while (
    i + 1 < ts.length &&
    (ts[i] as Tok).kind === "p" &&
    (ts[i] as Tok).text === "." &&
    ((ts[i + 1] as Tok).kind === "w" || (ts[i + 1] as Tok).kind === "q")
  ) {
    i += 2;
  }
  if (i < ts.length && (ts[i] as Tok).kind === "p" && (ts[i] as Tok).text === "*") i++;
  let startOfAction = true;
  let actions = 0;
  for (; i < ts.length; i++) {
    const t = ts[i] as Tok;
    if (t.kind === "p" && t.depth === 0 && t.text === ";") break;
    if (startOfAction) {
      if (t.kind !== "w" || t.text !== "ADD") return false;
      actions++;
      startOfAction = false;
      continue;
    }
    if (t.kind === "p" && t.depth === 0 && t.text === ",") startOfAction = true;
  }
  return actions > 0 && !startOfAction;
}

export function classify(sql: string): AgentClass {
  const ts = lex(sql);
  let verb = "";
  let multi = false;
  let hasWhere = false;
  let sawSemi = false;
  for (const t of ts) {
    if (sawSemi && !(t.kind === "p" && (t.text === ";" || t.text === ")"))) multi = true;
    if (t.kind === "p" && t.text === ";" && t.depth === 0) sawSemi = true;
    if (t.kind === "w") {
      if (verb === "") verb = t.text;
      if (t.text === "WHERE" && t.depth === 0) hasWhere = true;
    }
  }
  let exempt = false;
  if (verb === "INSERT" || verb === "CREATE" || verb === "COMMENT" || READ_VERBS.has(verb)) {
    exempt = true;
  } else if (verb === "UPDATE" || verb === "DELETE") exempt = hasWhere;
  else if (verb === "ALTER") exempt = alterOnlyAdds(ts);
  const needsName = !exempt || hasBareRemoveWord(ts);
  return { verb, multi, write: WRITE_VERBS.has(verb), hasWhere, destructive: multi || needsName };
}

export type SplitResult =
  | { parts: string[]; error?: undefined }
  | { parts: never[]; error: string };

// Cuts at top-level semicolons. A single statement is returned unchanged.
export function splitSql(sql: string): SplitResult {
  const ts = lex(sql);
  for (let i = 0; i + 1 < ts.length; i++) {
    if (
      (ts[i] as Tok).kind === "w" &&
      (ts[i] as Tok).text === "BEGIN" &&
      (ts[i + 1] as Tok).kind === "w" &&
      (ts[i + 1] as Tok).text === "ATOMIC"
    ) {
      return {
        parts: [],
        error:
          "BEGIN ATOMIC function bodies are not supported in the console: write the body as a quoted string ($$ ... $$) or use a desktop client",
      };
    }
  }
  const out: string[] = [];
  let first = -1;
  let last = -1;
  const flush = () => {
    if (first >= 0) out.push(sql.slice((ts[first] as Tok).start, (ts[last] as Tok).end));
    first = -1;
    last = -1;
  };
  ts.forEach((t, i) => {
    if (t.kind === "p" && t.text === ";" && t.depth === 0) {
      flush();
      return;
    }
    if (first < 0) first = i;
    last = i;
  });
  flush();
  if (out.length > MAX_STATEMENTS) {
    return {
      parts: [],
      error: `At most ${MAX_STATEMENTS} statements can run at once; this has ${out.length}.`,
    };
  }
  if (out.length === 1) return { parts: [sql] };
  return { parts: out };
}

const TX_CONTROL = new Set([
  "BEGIN",
  "START",
  "COMMIT",
  "END",
  "ROLLBACK",
  "ABORT",
  "SAVEPOINT",
  "RELEASE",
]);

// The rules that need no database. "" means the run may go on.
export function refusal(parts: string[], write: boolean, params: number): string {
  if (params > 0 && parts.length > 1) {
    return "Parameters work with a single statement.";
  }
  for (const [i, s] of parts.entries()) {
    const c = classify(s);
    if (c.verb === "COPY") {
      return "COPY is not supported here; use a desktop client for imports and exports.";
    }
    if (write) {
      const second = lex(s).filter((t) => t.kind === "w")[1]?.text;
      if (TX_CONTROL.has(c.verb) || (c.verb === "PREPARE" && second === "TRANSACTION")) {
        return `Statement ${i + 1}: transaction control (${c.verb.toLowerCase()}) is not allowed: a write run is already one all-or-nothing transaction.`;
      }
    }
  }
  return "";
}

// The statement as plain tokens: comments gone, every string, quoted name and
// dollar quote replaced by '' so keywords inside them are never mistaken for
// statements. Built on the same lexer as everything else here.
export function stripSql(sql: string): string {
  return lex(sql)
    .map((t) => (t.kind === "q" ? "''" : sql.slice(t.start, t.end)))
    .join(" ");
}
