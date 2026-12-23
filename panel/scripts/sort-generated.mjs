// drizzle-kit pull lists a table's indexes, foreign keys, unique and check
// constraints (schema.ts) and relations (relations.ts) in whatever order the
// catalog queries return them, which changes from run to run. CI compares the
// generated files with what's committed, so sort them into a fixed order.
// Called by post-gen.sh, before dedupe-relations.mjs (which keeps the first of
// a duplicate key, so the order has to be fixed first).
import { readFileSync, writeFileSync } from "node:fs";

// True column order of each composite foreign key, from `gen-db.ts fks`.
const fks = new Map(JSON.parse(readFileSync(process.argv[2], "utf8")).map((r) => [r.name, r]));
const camel = (s) => s.replace(/_(\w)/g, (_, c) => c.toUpperCase());

// A composite foreign key becomes a relation with one `fields` column and one
// `references` column. drizzle-kit picks the referenced column from the key's
// columns in a random order, and names the relation after it. Pick the first
// referenced column of the database's key, so the output is stable. The names
// derived from the old pick go in `renames`, applied to the whole file later.
const renames = new Map();
function fixRelation(entry, srcVar) {
  const body = entry.join("\n");
  const m = /fields: \[(\w+)\.(\w+)\],\n(\s*)references: \[(\w+)\.(\w+)\]/.exec(body);
  if (!m) return entry;
  const [whole, , a, , rt, b] = m;
  const firsts = new Set();
  for (const fk of fks.values()) {
    if (camel(fk.tbl) !== srcVar || camel(fk.ftbl) !== rt) continue;
    if (fk.cols.map(camel).includes(a) && fk.fcols.map(camel).includes(b))
      firsts.add(camel(fk.fcols[0]));
  }
  if (firsts.size !== 1) return entry;
  const [first] = firsts;
  if (first === b) return entry;
  renames.set(`${srcVar}_${a}_${rt}_${b}`, `${srcVar}_${a}_${rt}_${first}`);
  return body
    .replace(whole, whole.replace(/references: \[\w+\.\w+\]/, `references: [${rt}.${first}]`))
    .split("\n");
}

function fixFk(entry) {
  const body = entry.join("\n");
  const name = /name: "([^"]+)"/.exec(body)?.[1];
  const fk = fks.get(name);
  if (!fk) return entry;
  let out = body;
  for (const [label, names] of [
    ["columns", fk.cols],
    ["foreignColumns", fk.fcols],
  ]) {
    const re = new RegExp(`${label}: \\[([^\\]]*)\\]`);
    const have = re
      .exec(out)[1]
      .split(",")
      .map((x) => x.trim());
    const prefix = have[0].split(".")[0];
    const want = names.map((n) => `${prefix}.${camel(n)}`);
    if (want.length !== have.length || want.some((w) => !have.includes(w))) {
      throw new Error(`${name}: cannot map ${label} [${have}] to [${want}]`);
    }
    out = out.replace(re, `${label}: [${want.join(", ")}]`);
  }
  return out.split("\n");
}

const dir = new URL("../src/server/db/generated/", import.meta.url);

// Split `lines` into entries that start at lines matching `start`. The last
// entry of a relations block has no trailing comma; entries get one while
// sorted and the last one loses it again, to keep drizzle-kit's layout.
function sortEntries(lines, start, keyOf, trailingComma, srcVar) {
  const entries = [];
  for (const line of lines) {
    if (start.test(line) || entries.length === 0) entries.push([]);
    entries[entries.length - 1].push(line);
  }
  const text = entries.map((e) => {
    const last = e.length - 1;
    e[last] = e[last].replace(/,?$/, ",");
    const fixed = fixRelation(fixFk(e), srcVar);
    return { key: keyOf(fixed), body: fixed.join("\n") };
  });
  text.sort((a, b) =>
    a.key < b.key ? -1 : a.key > b.key ? 1 : a.body < b.body ? -1 : a.body > b.body ? 1 : 0,
  );
  const out = text.map((t) => t.body);
  if (!trailingComma) out[out.length - 1] = out[out.length - 1].replace(/,$/, "");
  return out;
}

const kindRank = { index: 0, uniqueIndex: 0, foreignKey: 1, primaryKey: 2, unique: 3, check: 4 };

// schema.ts: the array after `}, (table) => [` up to the closing `]);`.
function sortSchema(src) {
  const lines = src.split("\n");
  const out = [];
  for (let i = 0; i < lines.length; i++) {
    out.push(lines[i]);
    if (!/^\}, \(table\) => \[$/.test(lines[i])) continue;
    let j = i + 1;
    while (lines[j] !== "]);") j++;
    const keyOf = (e) => {
      const kind = /^\t(\w+)\(/.exec(e[0])?.[1];
      const name =
        /name: "([^"]+)"/.exec(e.join("\n"))?.[1] ?? /^\t\w+\("([^"]+)"/.exec(e[0])?.[1] ?? e[0];
      return `${kindRank[kind] ?? 9}:${kind}:${name}`;
    };
    out.push(...sortEntries(lines.slice(i + 1, j), /^\t\w/, keyOf, true));
    i = j - 1;
  }
  return out.join("\n");
}

// relations.ts: the entries of each `relations(x, ({...}) => ({ ... }));`.
function sortRelations(src) {
  const lines = src.split("\n");
  const out = [];
  for (let i = 0; i < lines.length; i++) {
    out.push(lines[i]);
    const rm = /^export const \w+ = relations\((\w+),/.exec(lines[i]);
    if (!rm) continue;
    let j = i + 1;
    while (lines[j] !== "}));") j++;
    const keyOf = (e) => /^\t(\w+):/.exec(e[0])?.[1] ?? e[0];
    out.push(...sortEntries(lines.slice(i + 1, j), /^\t\w+: (?:one|many)\(/, keyOf, false, rm[1]));
    i = j - 1;
  }
  return out.join("\n");
}

// Sort the names in `import { a, b } from "x"` lines; their order varies too.
function sortImports(src) {
  return src.replace(
    /^import \{ ([^}]+) \} from/gm,
    (_, names) => `import { ${names.split(", ").sort().join(", ")} } from`,
  );
}

// Sort the top-level `export const x = ...` blocks by name; drizzle-kit lists
// them in catalog order. Everything before the first block (imports, the bytea
// type) stays put. Tables only reference each other lazily, so order is free.
function sortBlocks(src) {
  const ending = /\n*$/.exec(src)[0];
  const parts = src.slice(0, src.length - ending.length).split(/\n\n(?=export const )/);
  const head = parts.filter((p) => !p.startsWith("export const "));
  const blocks = parts.filter((p) => p.startsWith("export const "));
  const nameOf = (b) => /^export const (\w+)/.exec(b)[1];
  blocks.sort((x, y) => (nameOf(x) < nameOf(y) ? -1 : nameOf(x) > nameOf(y) ? 1 : 0));
  return [...head, ...blocks].join("\n\n") + ending;
}

// Apply the relation renames collected by fixRelation (relations.ts only).
function applyRenames(src) {
  let out = src;
  for (const [from, to] of renames) out = out.replaceAll(`"${from}"`, `"${to}"`);
  return out;
}

for (const [name, fn] of [
  ["schema.ts", sortSchema],
  ["relations.ts", sortRelations],
]) {
  const file = new URL(name, dir);
  writeFileSync(file, sortImports(sortBlocks(applyRenames(fn(readFileSync(file, "utf8"))))));
}
