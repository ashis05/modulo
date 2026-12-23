import { createElement } from "react";
import { renderToStaticMarkup } from "react-dom/server";
import { describe, expect, it, vi } from "vitest";

vi.mock("@tanstack/react-router", () => ({
  Link: ({
    children,
    className,
    to,
    params,
    "aria-current": ariaCurrent,
  }: {
    children: unknown;
    className?: string;
    to: string;
    params?: Record<string, string>;
    "aria-current"?: string;
  }) =>
    createElement(
      "a",
      {
        className,
        href: params ? to.replace("$doc", params.doc ?? "") : to,
        "aria-current": ariaCurrent,
      },
      children as never,
    ),
}));

import { Docs, DocsNav } from "../src/web/routes/Docs";
import { DOCS, docGroups, FIRST_DOC, findDoc } from "../src/web/routes/docs/registry";

describe("the docs registry", () => {
  it("has unique slugs, titles and a first doc", () => {
    expect(new Set(DOCS.map((d) => d.slug)).size).toBe(DOCS.length);
    expect(new Set(DOCS.map((d) => d.title)).size).toBe(DOCS.length);
    expect(FIRST_DOC).toBe("getting-started");
    expect(findDoc("modulo-yml")).toBeDefined(); // the old URL keeps working
  });

  it("groups the entries in order", () => {
    expect(docGroups().map((g) => g.group)).toEqual(["Guides", "Reference"]);
  });
});

describe("the docs section", () => {
  it("lists every doc in the sidebar and marks the open one", () => {
    const html = renderToStaticMarkup(createElement(DocsNav, { active: "databases" }));
    for (const d of DOCS) {
      expect(html).toContain(`href="/docs/${d.slug}"`);
      expect(html).toContain(d.title);
    }
    expect(html.match(/aria-current="page"/g)).toHaveLength(1);
    expect(html).toMatch(/class="docs-item on"[^>]*aria-current="page"[^>]*>Databases</);
  });

  for (const d of DOCS) {
    it(`mounts ${d.slug}`, () => {
      const html = renderToStaticMarkup(createElement(Docs, { slug: d.slug }));
      expect(html).toContain("docs-nav");
      expect(html).toContain(`<h1>${d.title.replace(/&/g, "&amp;")}</h1>`);
      expect(html).toContain("<h2");
      expect(html).not.toContain("example.com/");
    });
  }

  it("says so for an unknown slug", () => {
    expect(renderToStaticMarkup(createElement(Docs, { slug: "nope" }))).toContain("No such doc");
  });
});
