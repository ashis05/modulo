import { IconServer } from "@tabler/icons-react";
import { type InfiniteData, useInfiniteQuery, useQuery } from "@tanstack/react-query";
import { useState } from "react";
import {
  Btn,
  Empty,
  ErrorBanner,
  ico,
  PageHeader,
  Rise,
  TableSkeleton,
  TextInput,
  Time,
} from "../components/ui";
import { useProjectAccess } from "../lib/access";
import { api, unwrap } from "../lib/api";
import { projectsQuery } from "../lib/queries";
import { useTitle } from "../lib/title";
import { NoAccess } from "./Members";

type Row = {
  id: number;
  ts: string;
  action: string;
  target: string | null;
  metadata: unknown;
  projectId: string | null;
  actor: { id: string | null; login: string | null; name: string | null } | null;
};

type Page = { items: Row[]; nextCursor: string | null };

function details(r: Row): string {
  const meta =
    r.metadata && typeof r.metadata === "object"
      ? Object.entries(r.metadata as Record<string, unknown>)
          .map(([k, v]) => `${k}: ${typeof v === "object" ? JSON.stringify(v) : String(v)}`)
          .join(", ")
      : "";
  return [r.target, meta].filter(Boolean).join(" · ");
}

function AuditTable({ platform, slug }: { platform: boolean; slug?: string }) {
  const [f, setF] = useState("all");
  const [text, setText] = useState("");
  const projects = useQuery({ ...projectsQuery, enabled: platform });
  const q = useInfiniteQuery<
    Page,
    Error,
    InfiniteData<Page, string | undefined>,
    unknown[],
    string | undefined
  >({
    queryKey: platform ? ["admin", "audit"] : ["project", slug, "audit"],
    initialPageParam: undefined as string | undefined,
    getNextPageParam: (last) => last.nextCursor ?? undefined,
    queryFn: async ({ pageParam }): Promise<Page> => {
      const query = { limit: "50", ...(pageParam ? { cursor: pageParam } : {}) };
      return (await (platform
        ? unwrap(api.admin.audit.$get({ query }))
        : unwrap(
            api.projects[":slug"].audit.$get({ param: { slug: slug ?? "" }, query }),
          ))) as Page;
    },
  });

  const cols = [
    "When",
    "Who",
    "Action",
    { h: "Details", cls: "grow hide-m" },
    ...(platform ? [{ h: "Project", cls: "hide-m" }] : []),
  ];

  if (q.error) return <ErrorBanner error={q.error} retry={() => void q.refetch()} />;
  if (q.isPending) return <TableSkeleton cols={cols} rows={5} />;
  const rows = q.data.pages.flatMap((p) => p.items);
  if (rows.length === 0) {
    return (
      <Empty icon={<IconServer {...ico} className="ico lg" />} title="Nothing recorded yet">
        Changes to access, members and projects show up here.
      </Empty>
    );
  }
  const projectName = new Map(projects.data?.projects.map((p) => [p.id, p.name]));
  // The filter chips are the action families actually present in what is loaded ("deploy",
  // "secret", ...), the first dotted segment of the action name.
  const family = (r: Row) => r.action.split(".")[0] ?? r.action;
  const families = [...new Set(rows.map(family))].sort();
  const needle = text.trim().toLowerCase();
  const shown = rows.filter(
    (r) =>
      (f === "all" || family(r) === f) &&
      (!needle ||
        [r.action, r.actor?.login ?? "", details(r)].join(" ").toLowerCase().includes(needle)),
  );
  return (
    <>
      <div className="pg-tools">
        <fieldset className="pg-seg" aria-label="Filter by kind">
          {["all", ...families].map((k) => (
            <button
              key={k}
              type="button"
              className={k === f ? "on" : undefined}
              aria-pressed={k === f}
              onClick={() => setF(k)}
            >
              {k}
            </button>
          ))}
        </fieldset>
        <div className="pg-q">
          <TextInput
            placeholder="filter events…"
            aria-label="Filter events"
            value={text}
            onChange={(e) => setText(e.target.value)}
          />
        </div>
        <span className="pg-sm pg-n" aria-live="polite">
          {shown.length} events
        </span>
      </div>
      <ul className="pg-panel" aria-label="Audit log">
        {shown.length === 0 && <li className="pg-row pg-none">No events match.</li>}
        {shown.map((r) => (
          <li key={r.id} className={platform ? "pg-row audit platform" : "pg-row audit"}>
            <span className="pg-sm">
              <Time iso={r.ts} />
            </span>
            {r.actor?.login ? (
              <span className="mono pg-actor">{r.actor.login}</span>
            ) : (
              <span className="mono pg-sm">system</span>
            )}
            <span className="mono act">{r.action}</span>
            <span className="det" title={details(r)}>
              {details(r)}
            </span>
            {platform && (
              <span className="pg-sm">{(r.projectId && projectName.get(r.projectId)) || "—"}</span>
            )}
          </li>
        ))}
      </ul>
      {q.hasNextPage && (
        <div style={{ marginTop: 12 }}>
          <Btn loading={q.isFetchingNextPage} onClick={() => void q.fetchNextPage()}>
            Load more
          </Btn>
        </div>
      )}
    </>
  );
}

export function PlatformAudit() {
  useTitle("Audit log");
  return (
    <div className="pg">
      <PageHeader
        label="platform · append-only"
        title="Audit log"
        sub="Everything on modulo. Who did what, never what the secret was."
      />
      <Rise i={1}>
        <AuditTable platform />
      </Rise>
      <Rise i={2}>
        <p className="muted sm" style={{ marginTop: 12 }}>
          Entries can't be edited or deleted.
        </p>
      </Rise>
    </div>
  );
}

export function ProjectAudit({ slug }: { slug: string }) {
  useTitle("Audit log");
  const access = useProjectAccess(slug);
  const sub = access.project?.name ?? slug;
  if (access.loading) return <PageHeader title="Audit log" sub={sub} />;
  if (!access.can("member.manage")) return <NoAccess needs={access.needs("member.manage")} />;
  return (
    <div className="pg">
      <PageHeader
        label={`${sub} · append-only`}
        title="Audit log"
        sub="Who did what, never what the secret was."
      />
      <Rise i={1}>
        <AuditTable platform={false} slug={slug} />
      </Rise>
      <Rise i={2}>
        <p className="muted sm" style={{ marginTop: 12 }}>
          Entries can't be edited or deleted.
        </p>
      </Rise>
    </div>
  );
}
