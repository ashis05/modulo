import { IconAlertTriangle, IconInfoCircle, IconTrash } from "@tabler/icons-react";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { useState } from "react";
import {
  type PlatformOverview as Data,
  DB_VOLUME_BUDGET_BYTES,
  type DiskSegmentKey,
  diskLevel,
} from "../../shared/platform";
import { Modal } from "../components/Dialog";
import { useToast } from "../components/Toast";
import {
  Banner,
  Btn,
  cx,
  ErrorBanner,
  ico,
  PageHeader,
  Rise,
  Skeleton,
  Table,
  Time,
} from "../components/ui";
import { api, unwrap } from "../lib/api";
import { errorMessage } from "../lib/errors";
import { useInstance } from "../lib/instance";
import { fmtBytes } from "../lib/obs";
import { platformQuery } from "../lib/queries";
import { useTitle } from "../lib/title";

const DASH = "-";

// What the nightly cleanup (the "prune_build_cache" job) really does. Keep this in
// step with agent/internal/prune: it frees unused BuildKit cache down to the
// agent's keep size, deletes old files in the agent's temp folder, and deletes
// build log lines and webhook records older than 30 days.
export const PRUNE_TEXT =
  "This runs the cleanup job now. It frees unused build cache beyond what the agent keeps " +
  "(12 GB unless changed), deletes old files in the agent's temp folder, and deletes build " +
  "logs and webhook records older than 30 days. It does not remove images, volumes, running " +
  "apps or databases. It uses the build slot, so a build may wait a little.";

const SEGMENTS: { key: DiskSegmentKey; label: string }[] = [
  { key: "images", label: "Images" },
  { key: "buildCache", label: "Build cache" },
  { key: "databaseVolumes", label: "Database volumes" },
  { key: "otherVolumes", label: "Other volumes" },
  { key: "other", label: "Everything else" },
];

const SOURCE_NOTES: Record<string, string> = {
  prometheus_not_configured: "Prometheus isn't set up, so server and disk numbers are missing.",
  docker_unavailable: "Docker didn't answer, so image and volume numbers are missing.",
  docker_not_configured:
    "The agent has no Docker connection, so image and volume numbers are missing.",
  disk_unavailable: "Prometheus has no disk numbers.",
  memory_unavailable: "Prometheus has no memory numbers.",
  cpu_unavailable: "Prometheus has no CPU numbers.",
  load_unavailable: "Prometheus has no load number.",
};

const JOB_LABEL: Record<string, string> = {
  build: "Build",
  deploy: "Deploy",
  prune_build_cache: "Cleanup",
  prune_registry: "Registry cleanup",
  delete_app: "Delete app",
};
const jobLabel = (t: string) => JOB_LABEL[t] ?? t.replaceAll("_", " ");

/** 5 s, 3 min, 2 h. */
export function span(seconds: number): string {
  const s = Math.max(0, Math.round(seconds));
  if (s < 60) return `${s} s`;
  if (s < 3600) return `${Math.round(s / 60)} min`;
  if (s < 86400) return `${Math.round(s / 3600)} h`;
  return `${Math.round(s / 86400)} d`;
}

const pct = (part: number | null, whole: number | null) =>
  part == null || whole == null || whole <= 0 ? 0 : Math.min(100, (part / whole) * 100);

function Row({
  label,
  value,
  share,
  tone,
}: {
  label: string;
  value: string;
  share: number;
  tone?: "warn" | "bad";
}) {
  return (
    <div className="row sm">
      <span className="muted" style={{ width: 130, flexShrink: 0 }}>
        {label}
      </span>
      <div className={cx("bar-m", "sp", tone)}>
        <i style={{ width: `${share}%` }} />
      </div>
      <span className="mono muted" style={{ width: 78, textAlign: "right", flexShrink: 0 }}>
        {value}
      </span>
    </div>
  );
}

function AgentCard({ agent }: { agent: Data["agent"] }) {
  return (
    <div className="card pad">
      <div className="label">Agent</div>
      {!agent ? (
        <div className="row" style={{ marginTop: 8 }}>
          <span className="st failed pill">
            <i aria-hidden="true" />
            No heartbeat
          </span>
        </div>
      ) : (
        <>
          <div className="row" style={{ marginTop: 8, flexWrap: "wrap" }}>
            <span className={cx("st pill", agent.healthy ? "ready" : "failed")}>
              <i aria-hidden="true" />
              {agent.healthy ? "Healthy" : "Not responding"}
            </span>
            <span className="muted sm">heartbeat {span(agent.silentSeconds)} ago</span>
          </div>
          <dl className="kv" style={{ marginTop: 14, gridTemplateColumns: "90px 1fr" }}>
            <dt>Version</dt>
            <dd className="mono">{agent.version ?? DASH}</dd>
            <dt>Up for</dt>
            <dd>{span((Date.parse(agent.lastSeenAt) - Date.parse(agent.startedAt)) / 1000)}</dd>
            <dt>Builds</dt>
            <dd>{agent.runningBuilds} running</dd>
          </dl>
        </>
      )}
    </div>
  );
}

function ServerCard({ stats }: { stats: NonNullable<Data["stats"]> | null }) {
  const memTotal = stats?.hostMemTotalBytes ?? null;
  const memAvail = stats?.hostMemAvailBytes ?? null;
  const memUsed = memTotal != null && memAvail != null ? memTotal - memAvail : null;
  const cpu = stats?.cpuBusyPct ?? null;
  const memShare = pct(memUsed, memTotal);
  return (
    <div className="card pad">
      <div className="label">Server</div>
      <div className="stack" style={{ gap: 12, marginTop: 12 }}>
        <div>
          <div className="row sm">
            <span>Memory</span>
            <span className="sp" />
            <span className="mono muted">
              {memUsed != null && memTotal != null
                ? `${fmtBytes(memUsed)} / ${fmtBytes(memTotal)}`
                : DASH}
            </span>
          </div>
          <div className={cx("bar-m", memShare >= 90 && "bad")} style={{ marginTop: 6 }}>
            <i style={{ width: `${memShare}%` }} />
          </div>
        </div>
        <div>
          <div className="row sm">
            <span>CPU</span>
            <span className="sp" />
            <span className="mono muted">{cpu != null ? `${cpu.toFixed(0)}%` : DASH}</span>
          </div>
          <div className={cx("bar-m", (cpu ?? 0) >= 90 && "bad")} style={{ marginTop: 6 }}>
            <i style={{ width: `${cpu ?? 0}%` }} />
          </div>
        </div>
        <div className="row sm">
          <span>Load, 1 min</span>
          <span className="sp" />
          <span className="mono muted">{stats?.load1 != null ? stats.load1.toFixed(2) : DASH}</span>
        </div>
      </div>
    </div>
  );
}

function DiskCard({ data }: { data: Data }) {
  const disk = data.stats?.disk ?? null;
  const total = disk?.totalBytes ?? null;
  const level = diskLevel(disk?.usedPct ?? null);
  const tone = level === "critical" ? "bad" : level === "warn" ? "warn" : undefined;
  const budget = data.databases.budgetBytes || DB_VOLUME_BUDGET_BYTES;
  return (
    <div className="card pad">
      <div className="row">
        <span className="label">Disk</span>
        <span className="sp" />
        <span
          className={cx("mono sm", !tone && "muted")}
          style={tone === "bad" ? { color: "var(--bad)" } : undefined}
        >
          {disk?.usedBytes != null && total != null
            ? `${fmtBytes(disk.usedBytes)} / ${fmtBytes(total)}`
            : DASH}
        </span>
      </div>
      <div className="stack" style={{ gap: 8, marginTop: 12 }}>
        {SEGMENTS.map((s) => {
          const bytes = disk?.segments.find((x) => x.key === s.key)?.bytes ?? null;
          return (
            <Row
              key={s.key}
              label={s.label}
              value={bytes == null ? DASH : fmtBytes(bytes)}
              share={pct(bytes, total)}
            />
          );
        })}
        <Row
          label="Free"
          value={disk?.freeBytes == null ? DASH : fmtBytes(disk.freeBytes)}
          share={pct(disk?.freeBytes ?? null, total)}
          tone={tone}
        />
      </div>
      <p className="faint sm" style={{ marginTop: 12 }}>
        Database volumes:{" "}
        {data.databases.volumeBytes == null
          ? DASH
          : `${fmtBytes(data.databases.volumeBytes)} of ${fmtBytes(budget)} budget`}
        {disk?.scaled && " · Docker's sizes overlap, so the parts are scaled to fit."}
      </p>
    </div>
  );
}

function QueueTable({ queue }: { queue: Data["queue"] }) {
  const now = Date.now();
  return (
    <div>
      <div className="sec-title" style={{ marginTop: 0 }}>
        <h2>Build queue</h2>
        <span className="muted sm">
          {queue.queued} waiting, {queue.running} running
          {queue.oldestQueuedSeconds != null &&
            `, oldest waiting ${span(queue.oldestQueuedSeconds)}`}
        </span>
      </div>
      {queue.jobs.length === 0 ? (
        <div className="card pad muted sm">Nothing is queued or running.</div>
      ) : (
        <Table
          label="Queued and running jobs"
          cols={[
            "Status",
            { h: "Job", cls: "grow" },
            { h: "Project", cls: "hide-m" },
            { h: "Time", cls: "r" },
          ]}
        >
          {queue.jobs.map((j) => (
            <tr key={j.id}>
              <td>
                <span className={cx("st", j.status === "running" ? "building" : "queued")}>
                  <i aria-hidden="true" />
                  {j.status === "running" ? "Running" : "Waiting"}
                </span>
              </td>
              <td className="grow">{jobLabel(j.type)}</td>
              <td className="hide-m">
                <span className="mono muted">{j.project ?? DASH}</span>
              </td>
              <td className="r">
                <span className="mono muted">{span((now - Date.parse(j.createdAt)) / 1000)}</span>
              </td>
            </tr>
          ))}
        </Table>
      )}
    </div>
  );
}

export function PlatformView({
  data,
  onPrune,
  prunePending,
}: {
  data: Data;
  onPrune: () => void;
  prunePending?: boolean;
}) {
  const stats = data.stats;
  const level = diskLevel(stats?.disk.usedPct ?? null);
  const notes = [
    ...new Set((stats?.sourceErrors ?? []).map((c) => SOURCE_NOTES[c]).filter(Boolean)),
  ];
  return (
    <>
      {data.agent && !data.agent.healthy && (
        <Banner tone="bad" icon={<IconAlertTriangle {...ico} />}>
          <b>The agent has been silent for {span(data.agent.silentSeconds)}.</b> Builds, deploys and
          this page's numbers won't update until it is back.
        </Banner>
      )}
      {!data.agent && (
        <Banner tone="bad" icon={<IconAlertTriangle {...ico} />}>
          <b>No agent has reported yet.</b> Builds and deploys won't run until it does.
        </Banner>
      )}
      {level !== "ok" && stats && (
        <Banner
          tone={level === "critical" ? "bad" : "run"}
          icon={<IconAlertTriangle {...ico} />}
          acts={
            <Btn size="sm" kind="primary" onClick={onPrune} loading={prunePending}>
              Prune now
            </Btn>
          }
        >
          <b>Disk is {stats.disk.usedPct}% full.</b>{" "}
          {level === "critical"
            ? "Builds and deploys can fail now. Free space soon."
            : "Free some space before it fills up."}
        </Banner>
      )}
      {!stats ? (
        <Banner tone="info" icon={<IconInfoCircle {...ico} />}>
          <b>No sample yet.</b> The agent records server and Docker numbers every 5 minutes.
        </Banner>
      ) : stats.stale ? (
        <Banner tone="run" icon={<IconInfoCircle {...ico} />}>
          <b>These numbers are old.</b> The last sample was <Time iso={stats.sampledAt} />.
        </Banner>
      ) : null}
      {notes.length > 0 && (
        <Banner tone="info" icon={<IconInfoCircle {...ico} />}>
          {notes.join(" ")}
        </Banner>
      )}
      <div className="grid g3" style={{ marginBottom: 12 }}>
        <Rise i={2}>
          <AgentCard agent={data.agent} />
        </Rise>
        <Rise i={3}>
          <ServerCard stats={stats} />
        </Rise>
        <Rise i={4}>
          <DiskCard data={data} />
        </Rise>
      </div>
      <Rise i={5}>
        <QueueTable queue={data.queue} />
      </Rise>
    </>
  );
}

export function PlatformOverview() {
  useTitle("Platform overview");
  const { name: instanceName } = useInstance();
  const qc = useQueryClient();
  const toast = useToast();
  const q = useQuery(platformQuery);
  const [confirm, setConfirm] = useState(false);

  const prune = useMutation({
    mutationFn: () => unwrap(api.admin.platform.prune.$post()),
    onSuccess: async () => {
      setConfirm(false);
      toast("Cleanup queued");
      await qc.invalidateQueries({ queryKey: ["admin", "platform"] });
    },
  });

  const stats = q.data?.stats;
  return (
    <div className="pg">
      <PageHeader
        label="platform · this server"
        title="Platform overview"
        sub={
          stats ? (
            <>
              as of <Time iso={stats.sampledAt} />
            </>
          ) : (
            instanceName
          )
        }
        acts={
          <Btn
            icon={<IconTrash {...ico} />}
            onClick={() => {
              prune.reset();
              setConfirm(true);
            }}
            disabled={!q.data}
          >
            Prune now
          </Btn>
        }
      />
      {q.error ? (
        <ErrorBanner error={q.error} retry={() => void q.refetch()} />
      ) : !q.data ? (
        <div className="grid g3">
          <Skeleton w="100%" h={150} />
          <Skeleton w="100%" h={150} />
          <Skeleton w="100%" h={150} />
        </div>
      ) : (
        <PlatformView
          data={q.data}
          onPrune={() => {
            prune.reset();
            setConfirm(true);
          }}
        />
      )}
      <Modal
        open={confirm}
        onOpenChange={setConfirm}
        title="Run the cleanup now?"
        description={PRUNE_TEXT}
        footer={
          <>
            <Btn onClick={() => setConfirm(false)}>Cancel</Btn>
            <Btn kind="primary" loading={prune.isPending} onClick={() => prune.mutate()}>
              Prune now
            </Btn>
          </>
        }
      >
        {prune.error && (
          <p className="sm" role="alert" style={{ color: "var(--bad)" }}>
            {errorMessage(prune.error)}
          </p>
        )}
      </Modal>
    </div>
  );
}
