import { IconArrowUpRight, IconFolders, IconPlus, IconSearch } from "@tabler/icons-react";
import { useQuery } from "@tanstack/react-query";
import { Link } from "@tanstack/react-router";
import { useState } from "react";
import { PageHeader } from "../components/PageHeader";
import { ago, Empty, ErrorBanner, ico, Rise, Skeleton, TextInput } from "../components/ui";
import { projectsQuery } from "../lib/queries";
import { useTitle } from "../lib/title";

// The filter box only earns its row once the list is long enough to need it.
const FILTER_FROM = 6;

function NewProjectLink({ primary = true }: { primary?: boolean }) {
  return (
    <Link to="/projects/new" className={primary ? "btn primary" : "btn"}>
      <IconPlus {...ico} />
      New project
    </Link>
  );
}

export function Projects() {
  useTitle("Projects");
  const { data, error, isPending, refetch } = useQuery(projectsQuery);
  const [filter, setFilter] = useState("");

  const header = (
    <PageHeader
      label={data ? `01 / ${data.projects.length} projects` : "projects"}
      title="Projects"
      sub="Everything deployed on this server."
      acts={<NewProjectLink />}
    />
  );

  if (error) {
    return (
      <>
        {header}
        <ErrorBanner error={error} retry={() => void refetch()} />
      </>
    );
  }
  if (isPending) {
    return (
      <>
        {header}
        <div className="pj-grid" aria-busy="true">
          {[0, 1, 2].map((i) => (
            <div key={i} className="pj-card rise" style={{ "--i": i + 1 } as React.CSSProperties}>
              <Skeleton w="45%" />
              <Skeleton w="30%" h={11} mt={10} />
              <Skeleton w="65%" h={11} mt={22} />
            </div>
          ))}
        </div>
      </>
    );
  }
  if (data.projects.length === 0) {
    return (
      <>
        {header}
        <Empty
          icon={<IconFolders {...ico} className="ico lg" />}
          title="No projects yet"
          action={<NewProjectLink />}
        >
          A project holds apps, databases and the people who can deploy them.
        </Empty>
      </>
    );
  }
  const q = filter.trim().toLowerCase();
  const shown = data.projects.filter(
    (p) => !q || p.name.toLowerCase().includes(q) || p.slug.includes(q),
  );
  return (
    <>
      {header}
      {data.projects.length >= FILTER_FROM && (
        <Rise i={1}>
          <div className="row" style={{ marginBottom: 14 }}>
            <TextInput
              icon={<IconSearch {...ico} />}
              placeholder="Filter projects"
              aria-label="Filter projects"
              value={filter}
              onChange={(e) => setFilter(e.target.value)}
            />
          </div>
        </Rise>
      )}
      {shown.length === 0 ? (
        <p className="muted sm">No project matches "{filter}".</p>
      ) : (
        <div className="pj-grid">
          {shown.map((p, i) => (
            <Link
              key={p.id}
              to="/projects/$slug"
              params={{ slug: p.slug }}
              className="pj-card rise"
              style={{ "--i": i + 1 } as React.CSSProperties}
            >
              <div className="pj-top">
                <div>
                  <div className="pj-nm">{p.name}</div>
                  <div className="pj-meta">{p.slug}</div>
                </div>
                <IconArrowUpRight {...ico} className="ico pj-arrow" />
              </div>
              <div className="pj-foot">
                <span>updated {ago(p.updatedAt)}</span>
                <span className="pj-chip">{p.role ?? "platform admin"}</span>
              </div>
            </Link>
          ))}
          {!q && (
            <Link
              to="/projects/new"
              className="pj-card pj-add rise"
              style={{ "--i": shown.length + 1 } as React.CSSProperties}
            >
              <span>
                <IconPlus {...ico} /> New project
              </span>
            </Link>
          )}
        </div>
      )}
    </>
  );
}
