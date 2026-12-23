import { IconAlertTriangle, IconCircleCheck } from "@tabler/icons-react";
import { useInfiniteQuery } from "@tanstack/react-query";
import { type ReactNode, useState } from "react";
import "../../styles/obs.css";
import {
  aroundWindow,
  type CrashRow,
  crashesIn24h,
  crashLabel,
  crashLines,
  type ObsTarget,
  obsErrorMessage,
  uptimeLabel,
} from "../../lib/obs";
import { crashesQuery } from "../../lib/queries";
import { Banner, Btn, ico, Time } from "../ui";
import type { Window } from "./HistoryLogs";

const KEEP_MS = 30 * 86_400_000;

export const crashDomId = (id: number) => `crash-${id}`;

// Used by a metrics graph's crash marker: bring the row into view and flash it.
export function showCrashRow(id: number): void {
  const el = document.getElementById(crashDomId(id));
  if (!el) return;
  el.scrollIntoView({ block: "center", behavior: "smooth" });
  el.focus({ preventScroll: true });
  el.classList.add("hit");
  setTimeout(() => el.classList.remove("hit"), 2500);
}

export type CrashLinks = {
  // "Show logs around this time": History at that window. Given only to people who can read logs.
  logs?: (w: Window, children: ReactNode) => ReactNode;
  deployment?: (id: string, children: ReactNode) => ReactNode;
};

// One row per crash. Facts for everyone with metrics access; the last lines and the
// logs link only when `canLines` (logs.view for an app, database.logs for a database).
export function CrashRows({
  crashes,
  canLines,
  links,
  now = Date.now(),
}: {
  crashes: CrashRow[];
  canLines: boolean;
  links: CrashLinks;
  now?: number;
}) {
  const [open, setOpen] = useState<Set<number>>(new Set());
  const toggle = (id: number) =>
    setOpen((s) => {
      const n = new Set(s);
      if (!n.delete(id)) n.add(id);
      return n;
    });

  return (
    <div className="cr-list">
      {crashes.map((c) => {
        const win = aroundWindow(c.occurredAt);
        const old = now - Date.parse(c.occurredAt) > KEEP_MS;
        const text = c.lastLines ? crashLines(c.lastLines) : [];
        const shown = open.has(c.id);
        return (
          <div key={c.id} id={crashDomId(c.id)} className="cr-row" tabIndex={-1}>
            <div className="cr-main">
              <span className="st failed">
                <i aria-hidden="true" />
                <b>{crashLabel(c)}</b>
              </span>
              <span className="when">
                <Time iso={c.occurredAt} />
              </span>
              <span className="muted">ran {uptimeLabel(c.uptimeSeconds)}</span>
              {c.deploymentId &&
                (links.deployment ? (
                  links.deployment(
                    c.deploymentId,
                    <span className="mono">{c.deploymentId.slice(-8)}</span>,
                  )
                ) : (
                  <span className="mono">{c.deploymentId.slice(-8)}</span>
                ))}
              <span className="sp" />
              {canLines && win && links.logs?.(win, "Show logs around this time")}
              {canLines && text.length > 0 && (
                <Btn
                  size="sm"
                  kind="ghost"
                  aria-expanded={shown}
                  aria-controls={`${crashDomId(c.id)}-lines`}
                  onClick={() => toggle(c.id)}
                >
                  {shown ? "Hide last lines" : "Show last lines"}
                </Btn>
              )}
              {canLines && text.length === 0 && (
                <span className="muted sm">
                  {old ? "Last lines are kept 30 days." : "No lines were saved."}
                </span>
              )}
            </div>
            {canLines && shown && text.length > 0 && (
              <pre className="cr-lines" id={`${crashDomId(c.id)}-lines`}>
                {text.join("\n")}
              </pre>
            )}
          </div>
        );
      })}
    </div>
  );
}

// The "Crashes" section under the metrics graphs, for an app or a database.
export function CrashList({
  target,
  canLines,
  links,
}: {
  target: ObsTarget;
  canLines: boolean;
  links: CrashLinks;
}) {
  const q = useInfiniteQuery(crashesQuery(target));
  const rows = q.data?.pages.flatMap((p) => p.crashes) ?? [];
  // The server decides whether lines come at all; the role only decides what is offered.
  const lines = canLines && (q.data?.pages[0]?.linesVisible ?? false);
  return (
    <section aria-labelledby="crashes-h" className="obs-sect">
      <h2 className="ap-h3 obs-h" id="crashes-h">
        Crashes
      </h2>
      <div className="ap-panel">
        {q.isError ? (
          <div className="obs-pad-m">
            <Banner
              tone="bad"
              acts={
                <Btn size="sm" onClick={() => void q.refetch()}>
                  Try again
                </Btn>
              }
            >
              <b>Couldn't load crashes.</b> {obsErrorMessage(q.error)}
            </Banner>
          </div>
        ) : q.isPending ? (
          <div className="obs-pad-l">
            <span className="ap-sk w-3/5" />
            <span className="ap-sk w-2/5 mt-2" />
          </div>
        ) : rows.length === 0 ? (
          <p className="ap-sm obs-quiet">
            <IconCircleCheck {...ico} className="ico obs-ico" />
            No crashes recorded.
          </p>
        ) : (
          <CrashRows crashes={rows} canLines={lines} links={links} />
        )}
        {q.hasNextPage && (
          <div className="obs-foot">
            <Btn size="sm" loading={q.isFetchingNextPage} onClick={() => void q.fetchNextPage()}>
              Show older crashes
            </Btn>
          </div>
        )}
      </div>
    </section>
  );
}

// The overview card for an app: the last crash and how many in 24 hours.
export function CrashCardView({
  crashes,
  link,
  now = Date.now(),
}: {
  crashes: CrashRow[];
  link?: (children: ReactNode) => ReactNode;
  now?: number;
}) {
  const last = crashes[0];
  const n24 = crashesIn24h(crashes, now);
  return (
    <div className="ap-card">
      <div className="top">
        <h3 className="ap-label">Crashes</h3>
        {link?.(<span className="ap-link ap-sm">See all</span>)}
      </div>
      <div>
        {last ? (
          <dl className="ap-kv">
            <dt>Last crash</dt>
            <dd>
              <span className="st failed">
                <i aria-hidden="true" />
                {crashLabel(last)}
              </span>{" "}
              <span className="ap-sm">
                <Time iso={last.occurredAt} />
              </span>
            </dd>
            <dt>Last 24 hours</dt>
            <dd>{n24 === 0 ? "None" : `${n24} ${n24 === 1 ? "crash" : "crashes"}`}</dd>
          </dl>
        ) : (
          <p className="ap-sm obs-flush">
            <IconCircleCheck {...ico} className="ico obs-ico" />
            No crashes recorded.
          </p>
        )}
      </div>
    </div>
  );
}

export function CrashCard({
  target,
  link,
}: {
  target: ObsTarget;
  link?: (c: ReactNode) => ReactNode;
}) {
  const q = useInfiniteQuery(crashesQuery(target));
  if (q.isError) {
    return (
      <div className="ap-card">
        <div className="ap-sm">
          <IconAlertTriangle {...ico} className="ico obs-ico" />
          Crashes aren't available right now.
        </div>
      </div>
    );
  }
  if (q.isPending) {
    return (
      <div className="ap-card" aria-busy="true">
        <span className="ap-sk" />
      </div>
    );
  }
  return <CrashCardView crashes={q.data.pages[0]?.crashes ?? []} link={link} />;
}
