import type { CrateEntry } from "@shared/contracts";
import {
  IconChevronRight,
  IconDownload,
  IconEye,
  IconFile,
  IconFolder,
  IconFolderPlus,
  IconLock,
  IconRefresh,
  IconSearch,
  IconTrash,
} from "@tabler/icons-react";
import { useCallback, useEffect, useRef, useState } from "react";
import {
  baseName,
  breadcrumbs,
  CrateRequestError,
  crateErrorMessage,
  downloadName,
  formatSize,
  joinKey,
  nameProblem,
  type PreviewKind,
  prettyJson,
  previewKind,
  readTextCapped,
  runRequest,
  type Transport,
  usableUrl,
} from "../lib/crates";
import type { CrateRow } from "../lib/queries";
import type { CratePerms } from "./CrateCard";
import { screenFiles, UploadPanel, useUploads } from "./CrateUploads";
import { Modal } from "./Dialog";
import { Gated } from "./Gated";
import { Banner, Btn, Empty, Field, ico, Table, TextInput, Time } from "./ui";

// The crate file browser. Listing, preview, download, new folder and delete. No
// object bytes pass through the panel: every transfer is a presigned URL from a sealed
// answer. Names and keys are untrusted text and are only ever drawn as text.

// ---- the pure view, so every role can be rendered in a test ---------------------

export type FileRow =
  | { kind: "folder"; prefix: string; name: string }
  | { kind: "file"; entry: CrateEntry; name: string };

export function rowsOf(
  prefix: string,
  folders: string[],
  entries: CrateEntry[],
  searching: boolean,
): FileRow[] {
  const out: FileRow[] = [];
  for (const f of folders) out.push({ kind: "folder", prefix: f, name: baseName(f) });
  for (const e of entries) {
    // A folder marker ("dir/") made by New folder is an object ending in a slash.
    if (e.key.endsWith("/") && !searching) continue;
    out.push({
      kind: "file",
      entry: e,
      name: searching ? e.key : e.key.slice(prefix.length) || baseName(e.key),
    });
  }
  return out;
}

export function FilesToolbar({
  perms,
  readOnly,
  onMkdir,
  onRefresh,
}: {
  perms: Pick<CratePerms, "upload" | "needs">;
  readOnly: boolean;
  onMkdir: () => void;
  onRefresh: () => void;
}) {
  return (
    <>
      <Btn size="sm" icon={<IconRefresh {...ico} />} aria-label="Refresh" onClick={onRefresh} />
      {perms.upload && (
        <Gated allowed={!readOnly} needs={perms.needs("crate.upload")}>
          <Btn size="sm" icon={<IconFolderPlus {...ico} />} disabled={readOnly} onClick={onMkdir}>
            New folder
          </Btn>
        </Gated>
      )}
    </>
  );
}

export function FilesView({
  rows,
  perms,
  searching,
  loading,
  onOpenFolder,
  onPreview,
  onDownload,
  onDelete,
}: {
  rows: FileRow[];
  perms: Pick<CratePerms, "delObject">;
  searching: boolean;
  loading: boolean;
  onOpenFolder: (prefix: string) => void;
  onPreview: (e: CrateEntry) => void;
  onDownload: (e: CrateEntry) => void;
  onDelete: (r: FileRow) => void;
}) {
  if (!loading && rows.length === 0) {
    return (
      <Empty
        icon={<IconFolder {...ico} className="ico lg" />}
        title={searching ? "No matches" : "Empty"}
      >
        {searching ? "Nothing in this folder starts with that." : "There are no files here yet."}
      </Empty>
    );
  }
  return (
    <Table
      label="Files"
      stack
      cols={["Name", { h: "Size", cls: "r" }, "Type", "Modified", { h: "", cls: "r" }]}
    >
      {rows.map((r) =>
        r.kind === "folder" ? (
          <tr key={`d:${r.prefix}`}>
            <td>
              <span className="cr-row-name">
                <IconFolder {...ico} />
                <button type="button" className="link" onClick={() => onOpenFolder(r.prefix)}>
                  <span>{r.name}/</span>
                </button>
              </span>
            </td>
            <td className="r muted">-</td>
            <td className="muted">folder</td>
            <td className="muted">-</td>
            <td className="r">
              {perms.delObject && (
                <Btn
                  size="sm"
                  kind="ghost"
                  icon={<IconTrash {...ico} />}
                  aria-label={`Delete the folder ${r.name}`}
                  onClick={() => onDelete(r)}
                />
              )}
            </td>
          </tr>
        ) : (
          <tr key={`f:${r.entry.key}`}>
            <td>
              <span className="cr-row-name">
                <IconFile {...ico} />
                <span className="mono">{r.name}</span>
              </span>
            </td>
            <td className="r mono">{formatSize(r.entry.size)}</td>
            <td className="muted mono">{r.entry.content_type ?? "-"}</td>
            <td className="muted">
              <Time iso={r.entry.last_modified} />
            </td>
            <td className="r">
              <span className="row" style={{ justifyContent: "flex-end", gap: 2 }}>
                {previewKind(r.entry.key, r.entry.content_type, r.entry.size) && (
                  <Btn
                    size="sm"
                    kind="ghost"
                    icon={<IconEye {...ico} />}
                    aria-label={`Preview ${r.name}`}
                    onClick={() => onPreview(r.entry)}
                  />
                )}
                <Btn
                  size="sm"
                  kind="ghost"
                  icon={<IconDownload {...ico} />}
                  aria-label={`Download ${r.name}`}
                  onClick={() => onDownload(r.entry)}
                />
                {perms.delObject && (
                  <Btn
                    size="sm"
                    kind="ghost"
                    icon={<IconTrash {...ico} />}
                    aria-label={`Delete ${r.name}`}
                    onClick={() => onDelete(r)}
                  />
                )}
              </span>
            </td>
          </tr>
        ),
      )}
    </Table>
  );
}

// ---- the gate: a viewer sees no browser at all ----------------------------------

export function FilesTab({
  slug,
  crate,
  perms,
}: {
  slug: string;
  crate: CrateRow;
  perms: CratePerms;
}) {
  if (!perms.browse) {
    return (
      <Banner tone="info" icon={<IconLock {...ico} />}>
        <b>The file browser needs the {perms.needs("crate.browse") ?? "developer"} role.</b> You can
        see this crate's size, links and settings, but not its files.
      </Banner>
    );
  }
  if (crate.status !== "ready") {
    return (
      <Empty icon={<IconFolder {...ico} className="ico lg" />} title="This crate isn't ready">
        {crate.status === "error"
          ? "It could not be set up. See the Settings tab."
          : "Try again when it shows Ready. This page checks every few seconds."}
      </Empty>
    );
  }
  return <CrateFiles slug={slug} crate={crate} perms={perms} />;
}

// ---- the browser ------------------------------------------------------------------

type Listing = { folders: string[]; entries: CrateEntry[]; cursor?: string };
type DeleteTarget = FileRow | null;

export function CrateFiles({
  slug,
  crate,
  perms,
}: {
  slug: string;
  crate: CrateRow;
  perms: CratePerms;
}) {
  const t: Transport = { slug, crate: crate.name };
  const tref = useRef(t);
  tref.current = t;

  const [prefix, setPrefix] = useState("");
  const [query, setQuery] = useState(""); // what is typed
  const [active, setActive] = useState(""); // the search that was run ("" = none)
  const [list, setList] = useState<Listing>({ folders: [], entries: [] });
  const [loading, setLoading] = useState(true);
  const [more, setMore] = useState(false);
  const [error, setError] = useState<unknown>(null);
  const [tick, setTick] = useState(0);
  const [mkdir, setMkdir] = useState(false);
  const [preview, setPreview] = useState<CrateEntry | null>(null);
  const [del, setDel] = useState<DeleteTarget>(null);
  const [refused, setRefused] = useState<{ name: string; reason: string }[]>([]);
  const [downloadErr, setDownloadErr] = useState<unknown>(null);
  const seq = useRef(0);

  const searching = active !== "";
  const refresh = useCallback(() => setTick((n) => n + 1), []);

  useEffect(() => {
    const mine = ++seq.current;
    const ctl = new AbortController();
    setLoading(true);
    setError(null);
    const body = active
      ? ({ op: "search", query: joinKey(prefix, active) } as const)
      : ({ op: "list", prefix } as const);
    void tick;
    runRequest(tref.current, "read", body, ctl.signal)
      .then((r) => {
        if (seq.current !== mine) return;
        setList({ folders: r.folders ?? [], entries: r.entries ?? [], cursor: r.next_cursor });
        setLoading(false);
      })
      .catch((e) => {
        if (seq.current !== mine || (e instanceof DOMException && e.name === "AbortError")) return;
        setError(e);
        setLoading(false);
      });
    return () => ctl.abort();
  }, [prefix, active, tick]);

  const loadMore = async () => {
    if (!list.cursor) return;
    setMore(true);
    try {
      const body = active
        ? ({ op: "search", query: joinKey(prefix, active), cursor: list.cursor } as const)
        : ({ op: "list", prefix, cursor: list.cursor } as const);
      const r = await runRequest(tref.current, "read", body);
      setList((l) => ({
        folders: [...l.folders, ...(r.folders ?? [])],
        entries: [...l.entries, ...(r.entries ?? [])],
        cursor: r.next_cursor,
      }));
    } catch (e) {
      setError(e);
    } finally {
      setMore(false);
    }
  };

  const uploads = useUploads({ slug, crate: crate.name, onUploaded: refresh });
  const readOnly = crate.overQuota;

  const onFiles = (files: File[]) => {
    const { ok, refused: no } = screenFiles(files, prefix, {
      quotaMb: crate.quotaMb,
      bytesUsed: crate.bytesUsed,
      queuedBytes: uploads.queuedBytes,
      overQuota: crate.overQuota,
    });
    setRefused(no);
    if (ok.length) uploads.add(ok.map((o) => ({ file: files[o.index] as File, key: o.key })));
  };

  const download = async (e: CrateEntry) => {
    setDownloadErr(null);
    try {
      const r = await runRequest(tref.current, "read", { op: "download", key: e.key });
      if (!usableUrl(r.url)) throw new CrateRequestError("internal");
      // The URL signs `response-content-disposition=attachment`, so the browser saves the
      // file and never renders it.
      const a = document.createElement("a");
      a.href = r.url;
      a.download = downloadName(e.key);
      a.rel = "noopener noreferrer";
      a.referrerPolicy = "no-referrer";
      document.body.append(a);
      a.click();
      a.remove();
    } catch (err) {
      setDownloadErr(err);
    }
  };

  const rows = rowsOf(prefix, list.folders, list.entries, searching);
  const crumbs = breadcrumbs(prefix);
  const go = (p: string) => {
    setQuery("");
    setActive("");
    setPrefix(p);
  };

  return (
    <div className="cr-section">
      <div className="cr-bar">
        <nav className="cr-crumbs" aria-label="Folder">
          {prefix === "" ? (
            <span className="cur">{crate.name}</span>
          ) : (
            <button type="button" onClick={() => go("")}>
              {crate.name}
            </button>
          )}
          {crumbs.map((c, i) => (
            <span key={c.prefix} className="row" style={{ gap: 2 }}>
              <IconChevronRight {...ico} />
              {i === crumbs.length - 1 ? (
                <span className="cur">{c.label}</span>
              ) : (
                <button type="button" onClick={() => go(c.prefix)}>
                  {c.label}
                </button>
              )}
            </span>
          ))}
        </nav>
        <search className="cr-search">
          <form
            onSubmit={(e) => {
              e.preventDefault();
              setActive(query.trim());
            }}
          >
            <TextInput
              icon={<IconSearch {...ico} />}
              value={query}
              placeholder="Name starts with"
              aria-label="Search this folder by the start of a name"
              autoComplete="off"
              spellCheck={false}
              onChange={(e) => {
                setQuery(e.target.value);
                if (e.target.value === "") setActive("");
              }}
            />
          </form>
        </search>
        <FilesToolbar
          perms={perms}
          readOnly={readOnly}
          onMkdir={() => setMkdir(true)}
          onRefresh={refresh}
        />
      </div>

      {crate.overQuota && (
        <Banner tone="bad" icon={<IconLock {...ico} />}>
          <b>Over quota.</b> Uploads and new folders are refused. Deleting files still works.
        </Banner>
      )}
      {perms.upload && !readOnly && (
        <UploadPanel
          items={uploads.items}
          refused={refused}
          onFiles={onFiles}
          onCancel={uploads.cancel}
          onClear={uploads.clearFinished}
          onDismissRefused={() => setRefused([])}
        />
      )}
      {!!downloadErr && <Banner tone="bad">{crateErrorMessage(downloadErr)}</Banner>}
      {error ? (
        <Banner tone="bad">
          {crateErrorMessage(error)}{" "}
          <button type="button" className="link" onClick={refresh}>
            Try again
          </button>
        </Banner>
      ) : (
        <FilesView
          rows={rows}
          perms={perms}
          searching={searching}
          loading={loading}
          onOpenFolder={go}
          onPreview={setPreview}
          onDownload={(e) => void download(e)}
          onDelete={setDel}
        />
      )}
      {loading && <p className="muted sm cr-note">Loading...</p>}
      {list.cursor && !loading && (
        <div>
          <Btn size="sm" loading={more} onClick={() => void loadMore()}>
            Load more
          </Btn>
        </div>
      )}

      <MkdirDialog
        key={mkdir ? "open" : "closed"}
        open={mkdir}
        onClose={() => setMkdir(false)}
        prefix={prefix}
        transport={t}
        onDone={() => {
          setMkdir(false);
          refresh();
        }}
      />
      <PreviewDialog
        key={`preview-${preview?.key ?? "none"}`}
        entry={preview}
        transport={t}
        onClose={() => setPreview(null)}
        onDownload={(e) => void download(e)}
      />
      <DeleteObjectsDialog
        key={`delete-${del ? (del.kind === "folder" ? del.prefix : del.entry.key) : "none"}`}
        target={del}
        transport={t}
        onClose={() => setDel(null)}
        onDone={() => {
          setDel(null);
          refresh();
        }}
      />
    </div>
  );
}

// ---- new folder ----------------------------------------------------------------

function MkdirDialog({
  open,
  onClose,
  prefix,
  transport,
  onDone,
}: {
  open: boolean;
  onClose: () => void;
  prefix: string;
  transport: Transport;
  onDone: () => void;
}) {
  const [name, setName] = useState("");
  const [busy, setBusy] = useState(false);
  const [err, setErr] = useState<unknown>(null);
  const problem = name ? nameProblem(name) : null;
  const valid = !!name && !nameProblem(name);
  const submit = async () => {
    if (!valid || busy) return;
    setBusy(true);
    setErr(null);
    try {
      await runRequest(transport, "write", { op: "mkdir", prefix, key: name.trim() });
      onDone();
    } catch (e) {
      setErr(e);
      setBusy(false);
    }
  };
  return (
    <Modal
      open={open}
      onOpenChange={(o) => !o && onClose()}
      title="New folder"
      description={prefix ? `Inside ${prefix}` : "At the top of the crate"}
      footer={
        <>
          <Btn onClick={onClose}>Cancel</Btn>
          <Btn kind="primary" loading={busy} disabled={!valid} onClick={() => void submit()}>
            Create folder
          </Btn>
        </>
      }
    >
      <form
        className="stack"
        style={{ gap: 14 }}
        onSubmit={(e) => {
          e.preventDefault();
          void submit();
        }}
      >
        <Field label="Name" hint={problem ?? undefined} error={!!problem}>
          <TextInput
            mono
            autoFocus
            value={name}
            autoComplete="off"
            spellCheck={false}
            error={!!problem}
            onChange={(e) => setName(e.target.value)}
          />
        </Field>
        {!!err && <Banner tone="bad">{crateErrorMessage(err)}</Banner>}
      </form>
    </Modal>
  );
}

// ---- preview -------------------------------------------------------------------
//
// Safety choices (see also the docs page):
//  - only image (png, jpeg, gif, webp, avif), plain text, JSON: html, svg and xml are never
//    previewed, and the signed URL carries a response-content-type override as well;
//  - an image is an <img> with no referrer, never an <object>, <embed> or <iframe>;
//  - text and JSON are fetched with no credentials, read up to 256 KB, and drawn with React's
//    text escaping inside <pre>: no innerHTML anywhere;
//  - PDF is download-only: the S3 host answers with X-Frame-Options: DENY, so an iframe could
//    not show it, and opening it in a tab would run the PDF viewer on the storage origin.

export type PreviewState =
  | { phase: "loading" }
  | { phase: "image"; url: string }
  | { phase: "text"; text: string; truncated: boolean }
  | { phase: "download-only"; why: string }
  | { phase: "failed"; error: unknown };

function PreviewDialog({
  entry,
  transport,
  onClose,
  onDownload,
}: {
  entry: CrateEntry | null;
  transport: Transport;
  onClose: () => void;
  onDownload: (e: CrateEntry) => void;
}) {
  const [state, setState] = useState<PreviewState>({ phase: "loading" });
  const tref = useRef(transport);
  tref.current = transport;
  const kind: PreviewKind | null = entry
    ? previewKind(entry.key, entry.content_type, entry.size)
    : null;

  useEffect(() => {
    if (!entry) return;
    if (kind === null || kind === "pdf") {
      setState({
        phase: "download-only",
        why:
          kind === "pdf"
            ? "PDFs open from the download, not in the browser here."
            : "This type of file can't be previewed.",
      });
      return;
    }
    const ctl = new AbortController();
    setState({ phase: "loading" });
    (async () => {
      const r = await runRequest(
        tref.current,
        "read",
        { op: "preview", key: entry.key },
        ctl.signal,
      );
      if (!usableUrl(r.url)) throw new CrateRequestError("internal");
      if (kind === "image") return setState({ phase: "image", url: r.url });
      const res = await fetch(r.url, {
        credentials: "omit",
        referrerPolicy: "no-referrer",
        signal: ctl.signal,
      });
      if (!res.ok) throw new CrateRequestError("failed", res.status);
      const { text, truncated } = await readTextCapped(res);
      setState({ phase: "text", text: kind === "json" ? prettyJson(text) : text, truncated });
    })().catch((e) => {
      if (e instanceof DOMException && e.name === "AbortError") return;
      setState({ phase: "failed", error: e });
    });
    return () => ctl.abort();
  }, [entry, kind]);

  return (
    <Modal
      open={!!entry}
      onOpenChange={(o) => !o && onClose()}
      title={entry ? baseName(entry.key) : "Preview"}
      description={
        entry ? `${formatSize(entry.size)} · ${entry.content_type ?? "unknown type"}` : undefined
      }
      wide
      footer={
        <>
          {entry && (
            <Btn icon={<IconDownload {...ico} />} onClick={() => onDownload(entry)}>
              Download
            </Btn>
          )}
          <Btn kind="primary" onClick={onClose}>
            Close
          </Btn>
        </>
      }
    >
      <div className="cr-preview" aria-live="polite">
        {state.phase === "loading" && <span className="muted">Loading preview...</span>}
        {state.phase === "failed" && <Banner tone="bad">{crateErrorMessage(state.error)}</Banner>}
        {state.phase === "download-only" && <span className="muted">{state.why}</span>}
        {state.phase === "image" && entry && (
          <img src={state.url} alt={baseName(entry.key)} referrerPolicy="no-referrer" />
        )}
        {state.phase === "text" && (
          <>
            <pre>{state.text}</pre>
            {state.truncated && (
              <span className="muted sm">Only the first 256 KB is shown. Download the rest.</span>
            )}
          </>
        )}
      </div>
    </Modal>
  );
}

// ---- delete --------------------------------------------------------------------

function DeleteObjectsDialog({
  target,
  transport,
  onClose,
  onDone,
}: {
  target: DeleteTarget;
  transport: Transport;
  onClose: () => void;
  onDone: () => void;
}) {
  // A folder is asked in two steps: the agent counts, then the person types the number.
  const [count, setCount] = useState<number | null>(null);
  const [typed, setTyped] = useState("");
  const [busy, setBusy] = useState(false);
  const [err, setErr] = useState<unknown>(null);
  const name = target ? (target.kind === "folder" ? `${target.name}/` : target.name) : "";

  const run = async () => {
    if (!target) return;
    setBusy(true);
    setErr(null);
    try {
      if (target.kind === "file") {
        await runRequest(transport, "write", { op: "delete", keys: [target.entry.key] });
      } else {
        await runRequest(transport, "write", {
          op: "delete",
          deletePrefix: true,
          prefix: target.prefix,
          confirm: count ?? undefined,
        });
      }
      onDone();
    } catch (e) {
      if (e instanceof CrateRequestError && e.code === "needs_confirm" && e.count !== undefined) {
        setCount(e.count);
        setTyped("");
        setBusy(false);
        return;
      }
      setErr(e);
      setBusy(false);
    }
  };

  const needsNumber = count !== null;
  const ok = !needsNumber || typed === String(count);
  return (
    <Modal
      open={!!target}
      onOpenChange={(o) => !o && onClose()}
      title={`Delete ${name}?`}
      description={
        needsNumber
          ? `This folder holds ${count} files. They are erased for good, and there is no backup.`
          : target?.kind === "folder"
            ? "Everything inside the folder is erased for good, and there is no backup. If it holds more than one file you will be asked to confirm the count."
            : "The file is erased for good, and there is no backup."
      }
      footer={
        <>
          <Btn onClick={onClose}>Cancel</Btn>
          <Btn
            kind="danger"
            icon={<IconTrash {...ico} />}
            loading={busy}
            disabled={!ok}
            onClick={() => void run()}
          >
            {needsNumber
              ? `Delete ${count} files`
              : target?.kind === "folder"
                ? "Continue"
                : "Delete file"}
          </Btn>
        </>
      }
    >
      <div className="stack" style={{ gap: 14 }}>
        {needsNumber && (
          <Field label={`Type ${count} to confirm`}>
            <TextInput
              mono
              autoFocus
              inputMode="numeric"
              value={typed}
              autoComplete="off"
              onChange={(e) => setTyped(e.target.value.trim())}
            />
          </Field>
        )}
        {!!err && <Banner tone="bad">{crateErrorMessage(err)}</Banner>}
      </div>
    </Modal>
  );
}
