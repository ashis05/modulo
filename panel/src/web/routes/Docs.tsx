import { IconBook } from "@tabler/icons-react";
import { Link } from "@tanstack/react-router";
import { Empty, ico, PageHeader } from "../components/ui";
import { useTitle } from "../lib/title";
import { docGroups, findDoc } from "./docs/registry";

// The docs section: a sticky doc nav on the left, one doc on the right. Static text with no API
// calls, so every signed-in user may read it. Entries come from docs/registry.tsx.

export function DocsNav({ active }: { active: string }) {
  return (
    <nav className="docs-nav" aria-label="Docs">
      {docGroups().map((g) => (
        <div key={g.group} className="docs-grp">
          <div className="docs-grp-h">{g.group}</div>
          {g.items.map((d) => (
            <Link
              key={d.slug}
              to="/docs/$doc"
              params={{ doc: d.slug }}
              className={d.slug === active ? "docs-item on" : "docs-item"}
              aria-current={d.slug === active ? "page" : undefined}
            >
              {d.title}
            </Link>
          ))}
        </div>
      ))}
    </nav>
  );
}

export function Docs({ slug }: { slug: string }) {
  const doc = findDoc(slug);
  useTitle(doc?.title ?? "Docs");
  const Body = doc?.component;
  return (
    <div className="docs">
      <DocsNav active={slug} />
      <div className="docs-main">
        {doc && Body ? (
          <>
            <PageHeader label="docs" title={doc.title} sub={doc.summary} />
            <div className="doc">
              <Body />
            </div>
          </>
        ) : (
          <Empty icon={<IconBook {...ico} className="ico lg" />} title="No such doc">
            Pick one from the list.
          </Empty>
        )}
      </div>
    </div>
  );
}
