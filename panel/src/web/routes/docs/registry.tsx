import type { ComponentType } from "react";
import { Crates } from "./Crates";
import { Databases } from "./Databases";
import { Frameworks } from "./Frameworks";
import { GettingStarted } from "./GettingStarted";
import { Migrations } from "./Migrations";
import { ModuloYml } from "./ModuloYml";

// The docs, in sidebar order. To add one: write a component in this folder and add an entry here.
// The slug is the URL (/docs/<slug>). Groups appear in the order they first show up.

export type DocEntry = {
  slug: string;
  title: string;
  group: string;
  /** One line under the page title. */
  summary: string;
  component: ComponentType;
};

export const DOCS: readonly DocEntry[] = [
  {
    slug: "getting-started",
    title: "Getting started",
    group: "Guides",
    summary: "From an empty project to a running app on its own URL.",
    component: GettingStarted,
  },
  {
    slug: "frameworks",
    title: "Frameworks and build",
    group: "Guides",
    summary: "How your code is built, what it must do, and examples per language.",
    component: Frameworks,
  },
  {
    slug: "databases",
    title: "Databases",
    group: "Guides",
    summary: "Postgres and Redis for your apps: add, link and connect.",
    component: Databases,
  },
  {
    slug: "crates",
    title: "Crates",
    group: "Guides",
    summary: "Private S3 storage for your apps: add, link, upload and use it from code.",
    component: Crates,
  },
  {
    slug: "migrations",
    title: "Migrations",
    group: "Guides",
    summary: "Run database migrations on every deploy, and undo them.",
    component: Migrations,
  },
  {
    slug: "modulo-yml",
    title: "modulo.yml",
    group: "Reference",
    summary: "An optional file in your repository that declares your apps and databases.",
    component: ModuloYml,
  },
];

export const FIRST_DOC = "getting-started";

export const findDoc = (slug: string) => DOCS.find((d) => d.slug === slug);

/** The entries grouped for the sidebar, groups in first-seen order. */
export function docGroups(
  docs: readonly DocEntry[] = DOCS,
): { group: string; items: DocEntry[] }[] {
  const out: { group: string; items: DocEntry[] }[] = [];
  for (const d of docs) {
    const g = out.find((x) => x.group === d.group);
    if (g) g.items.push(d);
    else out.push({ group: d.group, items: [d] });
  }
  return out;
}
