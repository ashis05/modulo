import { IconCloudUpload, IconX } from "@tabler/icons-react";
import { useCallback, useEffect, useRef, useState } from "react";
import {
  clearlyOverQuota,
  crateErrorMessage,
  formatSize,
  runRequest,
  type Transport,
  uploadFile,
  uploadKey,
} from "../lib/crates";
import { widthPct } from "../lib/cssom";
import { Btn, cx, ico } from "./ui";

// The upload queue. One file at a time; inside a file, parts go three at a time.
// The browser holds no key: every byte goes to a presigned URL from a sealed answer, and
// the URLs live in this module's memory only for the length of the upload.

export type UploadItem = {
  id: number;
  key: string;
  name: string;
  size: number;
  state: "queued" | "uploading" | "done" | "failed" | "cancelled";
  sent: number;
  error?: string;
};

export type Refusal = { name: string; reason: string };

/** Which of the chosen files may be queued, and why the others may not. Pure, so it is tested. */
export function screenFiles(
  files: { name: string; size: number }[],
  prefix: string,
  quota: { quotaMb: number; bytesUsed: number | null; queuedBytes: number; overQuota: boolean },
): { ok: { name: string; key: string; size: number; index: number }[]; refused: Refusal[] } {
  const ok: { name: string; key: string; size: number; index: number }[] = [];
  const refused: Refusal[] = [];
  let pending = quota.queuedBytes;
  for (const [index, f] of files.entries()) {
    const key = uploadKey(prefix, f.name);
    if (!key) {
      refused.push({ name: f.name, reason: "That name can't be used." });
    } else if (quota.overQuota) {
      refused.push({ name: f.name, reason: "The crate is over its quota." });
    } else if (clearlyOverQuota(pending + f.size, quota.quotaMb, quota.bytesUsed)) {
      refused.push({
        name: f.name,
        reason: `Not enough space left in the crate for ${formatSize(f.size)}.`,
      });
    } else {
      pending += f.size;
      ok.push({ name: f.name, key, size: f.size, index });
    }
  }
  return { ok, refused };
}

export function useUploads({
  slug,
  crate,
  onUploaded,
}: {
  slug: string;
  crate: string;
  onUploaded: () => void;
}) {
  const [items, setItems] = useState<UploadItem[]>([]);
  // The queue's truth lives in a ref so the loop can read it; state only mirrors it for drawing.
  const queue = useRef<UploadItem[]>([]);
  const update = useCallback((fn: (all: UploadItem[]) => UploadItem[]) => {
    queue.current = fn(queue.current);
    setItems(queue.current);
  }, []);
  const files = useRef(new Map<number, File>());
  const ctls = useRef(new Map<number, AbortController>());
  const nextId = useRef(1);
  const running = useRef(false);
  const alive = useRef(true);
  const done = useRef(onUploaded);
  done.current = onUploaded;

  useEffect(() => {
    alive.current = true;
    const live = ctls.current;
    return () => {
      alive.current = false;
      for (const c of live.values()) c.abort();
    };
  }, []);

  const patch = useCallback(
    (id: number, p: Partial<UploadItem>) => {
      if (!alive.current) return;
      update((all) => all.map((i) => (i.id === id ? { ...i, ...p } : i)));
    },
    [update],
  );

  const transport: Transport = { slug, crate };
  const tref = useRef(transport);
  tref.current = transport;

  const pump = useCallback(async () => {
    if (running.current) return;
    running.current = true;
    try {
      for (;;) {
        const next = queue.current.find((i) => i.state === "queued");
        if (!next || !alive.current) break;
        const file = files.current.get(next.id);
        if (!file) {
          patch(next.id, { state: "failed", error: "The file is no longer available." });
          continue;
        }
        const ctl = new AbortController();
        ctls.current.set(next.id, ctl);
        patch(next.id, { state: "uploading", sent: 0 });
        try {
          await uploadFile(
            file,
            next.key,
            { write: (body, signal) => runRequest(tref.current, "write", body, signal) },
            (sent) => patch(next.id, { sent }),
            ctl.signal,
          );
          patch(next.id, { state: "done", sent: next.size });
          done.current();
        } catch (err) {
          if (ctl.signal.aborted) patch(next.id, { state: "cancelled" });
          else patch(next.id, { state: "failed", error: uploadErrorText(err) });
        } finally {
          ctls.current.delete(next.id);
          files.current.delete(next.id);
        }
      }
    } finally {
      running.current = false;
    }
  }, [patch]);

  const add = useCallback(
    (picked: { file: File; key: string }[]) => {
      const added: UploadItem[] = picked.map(({ file, key }) => {
        const id = nextId.current++;
        files.current.set(id, file);
        return { id, key, name: file.name, size: file.size, state: "queued", sent: 0 };
      });
      update((all) => [...all, ...added]);
      void Promise.resolve().then(pump);
    },
    [pump, update],
  );

  const cancel = useCallback(
    (id: number) => {
      const ctl = ctls.current.get(id);
      if (ctl) ctl.abort();
      else {
        files.current.delete(id);
        update((all) =>
          all.map((i) => (i.id === id && i.state === "queued" ? { ...i, state: "cancelled" } : i)),
        );
      }
    },
    [update],
  );

  const clearFinished = useCallback(
    () => update((all) => all.filter((i) => i.state === "queued" || i.state === "uploading")),
    [update],
  );

  const queuedBytes = items
    .filter((i) => i.state === "queued" || i.state === "uploading")
    .reduce((n, i) => n + i.size, 0);

  return { items, add, cancel, clearFinished, queuedBytes };
}

function uploadErrorText(err: unknown): string {
  if (
    err &&
    typeof err === "object" &&
    "status" in err &&
    (err as { status: number }).status === 403
  ) {
    return "The storage server refused the upload. Try again.";
  }
  if (err instanceof Error && err.name === "PutError") return "The storage server refused a part.";
  return crateErrorMessage(err);
}

const STATE_TEXT: Record<UploadItem["state"], string> = {
  queued: "waiting",
  uploading: "uploading",
  done: "done",
  failed: "failed",
  cancelled: "cancelled",
};

// The queue and the drop target. Presentational: `onFiles` gets what the person chose.
export function UploadPanel({
  items,
  refused,
  onFiles,
  onCancel,
  onClear,
  onDismissRefused,
}: {
  items: UploadItem[];
  refused: Refusal[];
  onFiles: (files: File[]) => void;
  onCancel: (id: number) => void;
  onClear: () => void;
  onDismissRefused: () => void;
}) {
  const [over, setOver] = useState(false);
  const input = useRef<HTMLInputElement>(null);
  const finished = items.some((i) => i.state !== "queued" && i.state !== "uploading");
  return (
    <div className="stack" style={{ gap: 10 }}>
      <section
        className={cx("cr-drop", over && "over")}
        aria-label="Upload files"
        onDragOver={(e) => {
          e.preventDefault();
          setOver(true);
        }}
        onDragLeave={() => setOver(false)}
        onDrop={(e) => {
          e.preventDefault();
          setOver(false);
          const dropped = [...e.dataTransfer.files];
          if (dropped.length) onFiles(dropped);
        }}
      >
        <div className="row" style={{ justifyContent: "center", gap: 10 }}>
          <IconCloudUpload {...ico} />
          <span>Drop files here, or</span>
          <Btn size="sm" onClick={() => input.current?.click()}>
            Choose files
          </Btn>
        </div>
        <input
          ref={input}
          type="file"
          multiple
          hidden
          aria-label="Choose files to upload"
          onChange={(e) => {
            const chosen = [...(e.target.files ?? [])];
            e.target.value = "";
            if (chosen.length) onFiles(chosen);
          }}
        />
      </section>
      {refused.length > 0 && (
        <div className="banner bad" role="alert">
          <div>
            {refused.map((r) => (
              <div key={`${r.name}/${r.reason}`}>
                <b>{r.name}</b> was not uploaded. {r.reason}
              </div>
            ))}
          </div>
          <Btn size="sm" kind="ghost" onClick={onDismissRefused}>
            Dismiss
          </Btn>
        </div>
      )}
      {items.length > 0 && (
        <ul className="cr-queue" aria-label="Uploads">
          {items.map((i) => {
            const pct =
              i.size > 0 ? Math.round((i.sent / i.size) * 100) : i.state === "done" ? 100 : 0;
            return (
              <li key={i.id} className="cr-up">
                <span className="nm">{i.key}</span>
                <span className="row sm" style={{ gap: 8 }}>
                  <span className="muted">
                    {STATE_TEXT[i.state]}
                    {i.state === "uploading" ? ` ${pct}%` : ""} · {formatSize(i.size)}
                  </span>
                  {(i.state === "queued" || i.state === "uploading") && (
                    <Btn
                      size="sm"
                      kind="ghost"
                      icon={<IconX {...ico} />}
                      aria-label={`Cancel the upload of ${i.name}`}
                      onClick={() => onCancel(i.id)}
                    />
                  )}
                </span>
                {(i.state === "uploading" || i.state === "queued") && (
                  <div
                    className="bar-m"
                    role="progressbar"
                    aria-label={`Upload of ${i.name}`}
                    aria-valuemin={0}
                    aria-valuemax={100}
                    aria-valuenow={pct}
                  >
                    <i ref={widthPct(pct)} />
                  </div>
                )}
                {i.state === "failed" && <span className="sm err">{i.error}</span>}
              </li>
            );
          })}
        </ul>
      )}
      {finished && (
        <div>
          <Btn size="sm" kind="ghost" onClick={onClear}>
            Clear finished
          </Btn>
        </div>
      )}
    </div>
  );
}
