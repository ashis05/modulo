import { IconDownload, IconFileZip } from "@tabler/icons-react";
import { useMutation, useQuery } from "@tanstack/react-query";
import { useState } from "react";
import {
  type DumpStatus,
  dumpApi,
  dumpFailure,
  dumpFileUrl,
  dumpQuery,
  dumpRequestError,
  fmtDumpBytes,
} from "../lib/dumps";
import { errorMessage } from "../lib/errors";
import { Modal } from "./Dialog";
import { Banner, Btn, cx, ico } from "./ui";

// "Download SQL dump" on a Postgres database page. The page shows it only when the
// API's actions list has database.dump for the caller; the API refuses anyone else.
export function DatabaseDump({ slug, db }: { slug: string; db: string }) {
  const [asking, setAsking] = useState(false);
  const [dump, setDump] = useState<{ id: string; token: string } | null>(null);
  const [error, setError] = useState<string | null>(null);

  const start = useMutation({
    mutationFn: () => dumpApi.request(slug, db),
    onSuccess: (r) => {
      setDump({ id: r.id, token: r.token });
      setError(null);
      setAsking(false);
    },
    onError: (e) => {
      setError(dumpRequestError(e) ?? errorMessage(e));
      setAsking(false);
    },
  });
  const status = useQuery(dumpQuery(slug, db, dump?.id ?? null));
  const s = status.data?.status as DumpStatus | undefined;
  const open = s === "queued" || s === "running" || s === "ready" || s === "downloading";

  return (
    <div className="dump">
      <Btn
        icon={<IconFileZip {...ico} />}
        onClick={() => setAsking(true)}
        disabled={start.isPending || open}
        loading={start.isPending}
      >
        Download SQL dump
      </Btn>
      <Modal
        open={asking}
        onOpenChange={setAsking}
        title="Download a SQL dump?"
        description="This makes a full copy of every row in this database, as plain SQL (gzip-compressed). It is not encrypted. The download link works once and expires 10 minutes after the dump is ready."
        footer={
          <>
            <Btn onClick={() => setAsking(false)}>Cancel</Btn>
            <Btn kind="primary" onClick={() => start.mutate()} loading={start.isPending}>
              Make the dump
            </Btn>
          </>
        }
      >
        <p className="hint">
          Anyone who gets the file can read all your data. If the browser stops the download part
          way, the link is used up and you make a new dump.
        </p>
      </Modal>
      {(error || dump) && (
        <div className="dumpbar">
          {error && (
            <Banner tone="bad">
              <b>Couldn't start the dump.</b> {error}
            </Banner>
          )}
          {dump && (
            <DumpState slug={slug} db={db} dump={dump} data={status.data} err={status.error} />
          )}
        </div>
      )}
    </div>
  );
}

export function DumpState({
  slug,
  db,
  dump,
  data,
  err,
}: {
  slug: string;
  db: string;
  dump: { id: string; token: string };
  data:
    | { status: string; expiresAt: string | null; bytes: number | null; errorCode: string | null }
    | undefined;
  err: unknown;
}) {
  if (err && !data) {
    return (
      <Banner tone="bad">
        <b>Couldn't check the dump.</b> {errorMessage(err)}
      </Banner>
    );
  }
  const s = (data?.status ?? "queued") as DumpStatus;
  if (s === "queued" || s === "running") {
    return (
      <Banner tone="run">
        <b>Making the dump.</b> It can take a minute or more for a big database. You can stay on
        this page.
      </Banner>
    );
  }
  if (s === "ready") {
    const left = data?.expiresAt ? new Date(data.expiresAt).toLocaleTimeString() : "soon";
    return (
      <Banner
        tone="ok"
        acts={
          <a
            className={cx("btn", "primary")}
            href={dumpFileUrl(slug, db, dump.id, dump.token)}
            download
          >
            <IconDownload {...ico} />
            Download
          </a>
        }
      >
        <b>Your dump is ready</b>
        {data?.bytes != null ? ` (${fmtDumpBytes(data.bytes)} compressed)` : ""}. The link works
        once and expires at {left}.
      </Banner>
    );
  }
  if (s === "downloading") {
    return (
      <Banner tone="run">
        <b>Downloading.</b> If it stops part way, make a new dump: the link can't be used again.
      </Banner>
    );
  }
  if (s === "done") {
    return (
      <Banner tone="ok">
        <b>Downloaded.</b> The copy on the server is gone. Make a new dump if you need another.
      </Banner>
    );
  }
  return (
    <Banner tone="bad">
      <b>{s === "expired" ? "The dump expired." : "The dump failed."}</b>{" "}
      {dumpFailure(data?.errorCode ?? null, s)}
    </Banner>
  );
}
