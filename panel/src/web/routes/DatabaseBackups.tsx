import { IconAlertTriangle, IconDatabaseExport } from "@tabler/icons-react";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { Link } from "@tanstack/react-router";
import type { ReactNode } from "react";
import { BackupList } from "../components/BackupList";
import { useToast } from "../components/Toast";
import { Banner, Btn, Empty, ErrorBanner, ico, PageHeader, Skeleton, Time } from "../components/ui";
import { backupRunApi, dbBackupsQuery, formatBytes } from "../lib/backups";
import { errorMessage } from "../lib/errors";

// The backups page of a database: newest first, with "Back up now" when the API says it
// would work, and Restore per finished backup. The three figures under the header are worked out
// from the list the API already returns.
export function DatabaseBackups({
  slug,
  db,
  acts,
}: {
  slug: string;
  db: string;
  // The Download SQL dump button, when the caller may use it (built by the section view).
  acts?: ReactNode;
}) {
  const qc = useQueryClient();
  const toast = useToast();
  const q = useQuery(dbBackupsQuery(slug, db));
  const run = useMutation({
    mutationFn: () => backupRunApi.now(slug, db),
    onSuccess: async () => {
      toast("Backup queued");
      await qc.invalidateQueries({ queryKey: ["project", slug, "databases", db, "backups"] });
    },
  });
  const page = (body: ReactNode, header?: { sub?: ReactNode; acts?: ReactNode }) => (
    <div className="db-page bk">
      <PageHeader
        label={`${db} · backups`}
        title="Backups"
        sub={header?.sub}
        acts={
          header?.acts || acts ? (
            <>
              {header?.acts}
              {acts}
            </>
          ) : undefined
        }
      />
      {body}
    </div>
  );

  if (q.isPending) return page(<Skeleton w="100%" h={160} />);
  if (q.isError) return page(<ErrorBanner error={q.error} retry={() => void q.refetch()} />);
  const d = q.data;

  if (!d.configured) {
    return page(
      <Empty icon={<IconDatabaseExport {...ico} className="ico lg" />} title="Backups are off">
        This project has no backup bucket yet.{" "}
        <Link to="/projects/$slug/backups" params={{ slug }}>
          Open the project's Backups page
        </Link>{" "}
        to set one up.
      </Empty>,
    );
  }
  const redisNote = d.database.kind === "redis";
  const done = d.backups.filter((b) => b.status === "done");
  const last = done[0];
  const stored = done.reduce((n, b) => n + (b.sizeBytes ?? 0), 0);
  return page(
    <>
      <div className="grid g3 bk-stats">
        <div className="card">
          <div className="label">last success</div>
          <div className="big num">
            {last ? <Time iso={last.finishedAt ?? last.createdAt} /> : "none yet"}
          </div>
        </div>
        <div className="card">
          <div className="label">stored</div>
          <div className="big num">{formatBytes(stored)}</div>
        </div>
        <div className="card">
          <div className="label">next run</div>
          <div className="big num">
            {d.nextBackupAt && d.scheduled ? <Time iso={d.nextBackupAt} /> : "not scheduled"}
          </div>
        </div>
      </div>
      {run.error && <Banner tone="bad">{errorMessage(run.error)}</Banner>}
      {redisNote && (
        <Banner tone="info" icon={<IconAlertTriangle {...ico} />}>
          Redis backups can be made, but restoring one from this page isn't available yet.
        </Banner>
      )}
      <BackupList
        slug={slug}
        backups={d.backups}
        empty="Nothing has been backed up for this database yet. Backups run every night, or press Back up now."
      />
    </>,
    {
      sub: d.backupNowBlocked ? (
        <span>{blockedText(d.backupNowBlocked)}</span>
      ) : d.nextBackupAt && d.scheduled ? (
        <span>Next backup around {new Date(d.nextBackupAt).toLocaleString()}.</span>
      ) : undefined,
      acts: d.actions.backupNow ? (
        <Btn
          kind="primary"
          icon={<IconDatabaseExport {...ico} />}
          loading={run.isPending}
          onClick={() => run.mutate()}
        >
          Back up now
        </Btn>
      ) : undefined,
    },
  );
}

function blockedText(code: string): string {
  switch (code) {
    case "target_disabled":
      return "Backups are paused for this project.";
    case "target_untested":
      return "The connection test hasn't passed yet.";
    case "not_ready":
      return "The database isn't running.";
    case "redis_not_included":
      return "This project's backups don't include Redis.";
    case "backup_running":
      return "A backup is already waiting or running.";
    default:
      return "Backups aren't set up for this project.";
  }
}
