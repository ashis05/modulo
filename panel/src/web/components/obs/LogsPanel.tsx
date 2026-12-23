import { IconHistory, IconLock, IconServerOff, IconShieldHalf } from "@tabler/icons-react";
import { useEffect, useState } from "react";
import "../../styles/obs.css";
import type { ObsTarget } from "../../lib/obs";
import { Empty, ico } from "../ui";
import { HistoryLogs, type Window } from "./HistoryLogs";
import { LiveLogs } from "./LiveLogs";

export function logsNotice(kind: ObsTarget["kind"], dbKind?: string): string {
  if (kind === "app") {
    return "Logs show everything your app prints. modulo hides your env var values (4 characters or more), but it can't know about other secrets, encoded values, or values you changed since the line was logged.";
  }
  const name = dbKind === "redis" ? "Redis" : "Postgres";
  return `${name} logs the statements that fail, with their data. modulo hides this database's passwords and connection URL, but it can't know about other secrets.`;
}

// The logs screen without its page: Live and History for one app or database.
export function LogsPanel({
  target,
  allowed,
  needs,
  running,
  dbKind,
  initialWindow,
}: {
  target: ObsTarget;
  allowed: boolean; // hides only: the API decides
  needs?: string;
  running?: boolean; // false: nothing has been deployed (or the database isn't ready)
  dbKind?: string;
  initialWindow?: Window | null;
}) {
  const [mode, setMode] = useState<"live" | "history">(initialWindow ? "history" : "live");
  const from = initialWindow?.from;
  // A crash link to this page again (another window) switches to History.
  useEffect(() => {
    if (from) setMode("history");
  }, [from]);

  if (!allowed) {
    return (
      <Empty
        icon={<IconLock {...ico} className="ico lg" />}
        title={target.kind === "app" ? "Logs need a higher role" : "Logs need the developer role"}
      >
        {target.kind === "database"
          ? "A database's logs can include the data behind failed statements, so only developers and up can read them."
          : "Ask a project admin for access."}
        {needs ? ` Needs the ${needs} role.` : ""}
      </Empty>
    );
  }

  const filename = `${target.name}-logs`;
  return (
    <>
      <div className="obs-top">
        <fieldset className="obs-seg" aria-label="Log view">
          <button type="button" aria-pressed={mode === "live"} onClick={() => setMode("live")}>
            <span className="st ready only">
              <i aria-hidden="true" />
            </span>
            Live
          </button>
          <button
            type="button"
            aria-pressed={mode === "history"}
            onClick={() => setMode("history")}
          >
            <IconHistory {...ico} />
            History
          </button>
        </fieldset>
      </div>
      {running === false && mode === "live" ? (
        <Empty
          icon={<IconServerOff {...ico} className="ico lg" />}
          title={target.kind === "app" ? "Nothing is running yet" : "This database isn't running"}
        >
          {target.kind === "app"
            ? "Live logs start after the first deployment goes live. History shows anything from earlier."
            : "Live logs start when it's running. History shows anything from earlier."}
        </Empty>
      ) : mode === "live" ? (
        <LiveLogs key="live" target={target} filename={filename} />
      ) : (
        <HistoryLogs
          key={initialWindow ? `${initialWindow.from}/${initialWindow.to}` : "history"}
          target={target}
          filename={filename}
          initialWindow={initialWindow}
        />
      )}
      <p className="obs-note">
        <IconShieldHalf {...ico} />
        <span>{logsNotice(target.kind, dbKind)}</span>
      </p>
    </>
  );
}
