import type { DbCell, DbColumn, DbRedisItem, DbResultBody } from "@shared/contracts";
import { IconClock, IconSearch, IconTrash } from "@tabler/icons-react";
import { useEffect, useState } from "react";
import { ConfirmWrite } from "../components/ConfirmWrite";
import { Modal } from "../components/Dialog";
import { GridSheet } from "../components/GridSheet";
import { Select } from "../components/Select";
import { Banner, Btn, Field, ico, PageHeader, Tag, TextInput } from "../components/ui";
import { WritesOnBanner, WriteToggle } from "../components/WriteToggle";
import { dbErrorMessage, formatBytes, formatCount, formatTtl, useDbRun } from "../lib/dbRequest";

const TYPES = ["all", "string", "hash", "list", "set", "zset", "stream"] as const;
const SCAN_COUNT = 1000;

// Collection members as a grid. A column that no item uses (field for lists
// and sets, score for hashes) is left out.
export function itemGrid(items: DbRedisItem[]): { columns: DbColumn[]; rows: DbCell[][] } {
  const field = items.some((i) => i.field !== undefined);
  const score = items.some((i) => i.score !== undefined);
  const columns: DbColumn[] = [
    ...(field ? [{ name: "field", type: "text" }] : []),
    { name: "value", type: "text" },
    ...(score ? [{ name: "score", type: "float" }] : []),
  ];
  const rows = items.map((i) => [
    ...(field ? [{ v: i.field }] : []),
    i.value,
    ...(score ? [{ v: i.score === undefined ? undefined : String(i.score) }] : []),
  ]);
  return { columns, rows };
}

function errorText(res: DbResultBody | undefined, state: { phase: string; error?: unknown }) {
  if (state.phase === "failed") return dbErrorMessage(state.error);
  return res?.error?.message ?? null;
}

type KeyView = {
  type?: string;
  ttl?: number;
  size?: number;
  value?: DbCell;
  items: DbRedisItem[];
  cursor?: string;
};

export function RedisKeys({ slug, db, canWrite }: { slug: string; db: string; canWrite: boolean }) {
  const scanRun = useDbRun(slug, db);
  const keyRun = useDbRun(slug, db);
  const writeRun = useDbRun(slug, db);

  const [pattern, setPattern] = useState("*");
  const [type, setType] = useState<(typeof TYPES)[number]>("all");
  const [keys, setKeys] = useState<string[]>([]);
  // From the scan: Items[i] describes Keys[i] (type in value.v, TTL in ms in score).
  const [meta, setMeta] = useState<Record<string, { type?: string; ttlMs?: number }>>({});
  const [cursor, setCursor] = useState<string | null>(null); // null = not scanned yet
  const [scanned, setScanned] = useState(0);
  const [selected, setSelected] = useState<string | null>(null);
  const [view, setView] = useState<KeyView | null>(null);
  const [writes, setWrites] = useState(false);
  const [confirmDel, setConfirmDel] = useState(false);
  const [ttlOpen, setTtlOpen] = useState(false);
  const [ttlText, setTtlText] = useState("3600");
  const [writeError, setWriteError] = useState<string | null>(null);

  const writesOn = writes && canWrite;

  const scan = async (more: boolean) => {
    const res = await scanRun.run("read", {
      op: "redis.scan",
      pattern: pattern === "" ? "*" : pattern,
      ...(type !== "all" ? { type } : {}),
      cursor: more && cursor ? cursor : "0",
      count: SCAN_COUNT,
    });
    if (!res || res.error) return;
    setKeys((prev) => (more ? [...prev, ...(res.keys ?? [])] : (res.keys ?? [])));
    const got: Record<string, { type?: string; ttlMs?: number }> = {};
    (res.keys ?? []).forEach((k, i) => {
      const it = res.items?.[i];
      if (it) got[k] = { type: it.value.v ?? undefined, ttlMs: it.score };
    });
    setMeta((prev) => (more ? { ...prev, ...got } : got));
    setCursor(res.cursor ?? "0");
    setScanned((n) => (more ? n : 0) + SCAN_COUNT);
    if (!more) {
      setSelected(null);
      setView(null);
    }
  };

  const loadKey = async (key: string, more = false) => {
    const res = await keyRun.run("read", {
      op: "redis.key",
      key,
      ...(more && view?.cursor && view.cursor !== "0" ? { cursor: view.cursor } : {}),
    });
    if (!res || res.error) return;
    setView((prev) => ({
      type: res.type,
      ttl: res.ttl,
      size: res.size,
      value: res.value,
      cursor: res.cursor,
      items: [...(more ? (prev?.items ?? []) : []), ...(res.items ?? [])],
    }));
  };

  // First scan on arrival.
  // biome-ignore lint/correctness/useExhaustiveDependencies: run once; later scans are explicit
  useEffect(() => {
    void scan(false);
  }, []);

  const pick = (key: string) => {
    setSelected(key);
    setView(null);
    setWriteError(null);
    void loadKey(key);
  };

  const afterWrite = (res: DbResultBody | undefined, state: typeof writeRun.state) => {
    if (!res || res.error) {
      setWriteError(errorText(res, state) ?? "That didn't work. Try again.");
      return false;
    }
    setWriteError(null);
    return true;
  };

  const del = async () => {
    if (!selected) return;
    const res = await writeRun.run("write", {
      op: "redis.del",
      keys: [selected],
      confirm: "simple",
    });
    setConfirmDel(false);
    if (res && !res.error) {
      setKeys((k) => k.filter((x) => x !== selected));
      setSelected(null);
      setView(null);
      setWriteError(null);
    } else {
      setWriteError(res?.error?.message ?? "That didn't work. Try again.");
    }
  };

  const setTtl = async (seconds: number | null) => {
    if (!selected) return;
    const res = await writeRun.run("write", { op: "redis.expire", key: selected, seconds });
    if (afterWrite(res, writeRun.state)) {
      setTtlOpen(false);
      void loadKey(selected);
    }
  };

  const ttlSeconds = Number(ttlText);
  const ttlValid = Number.isInteger(ttlSeconds) && ttlSeconds >= 1;
  const scanning = scanRun.state.phase === "running";
  const scanError =
    scanRun.state.phase === "failed"
      ? dbErrorMessage(scanRun.state.error)
      : scanRun.state.phase === "done"
        ? (scanRun.state.result.error?.message ?? null)
        : null;
  const keyError =
    keyRun.state.phase === "failed"
      ? dbErrorMessage(keyRun.state.error)
      : keyRun.state.phase === "done"
        ? (keyRun.state.result.error?.message ?? null)
        : null;
  const writeBlockedHint = !canWrite ? "Needs the admin role" : "Turn on Allow writes first";
  const hasMore = cursor !== null && cursor !== "0";

  return (
    <div className="db-page rk">
      <PageHeader
        label={`${db} · redis`}
        title="Keys"
        sub="Names only until you pick one. Scans a page of keys at a time."
        acts={<WriteToggle on={writes} onChange={setWrites} allowed={canWrite} />}
      />
      {writesOn && (
        <WritesOnBanner
          onTurnOff={() => setWrites(false)}
          what="Deleting a key or changing its expiry takes effect at once."
        />
      )}
      <form
        className="rk-scan"
        onSubmit={(e) => {
          e.preventDefault();
          void scan(false);
        }}
      >
        <div className="rk-scanrow">
          <div className="rk-pat">
            <TextInput
              mono
              icon={<IconSearch {...ico} />}
              aria-label="Key pattern"
              value={pattern}
              maxLength={256}
              autoComplete="off"
              spellCheck={false}
              onChange={(e) => setPattern(e.target.value)}
            />
          </div>
          <div className="rk-type">
            <Select
              label="Key type"
              value={type}
              options={TYPES.map((t) => ({ value: t, label: t }))}
              onValueChange={(v) => setType(v as (typeof TYPES)[number])}
            />
          </div>
          <Btn
            kind="primary"
            size="sm"
            type="submit"
            loading={scanning}
            icon={<IconSearch {...ico} />}
          >
            Scan
          </Btn>
        </div>
        <p className="faint rk-hint">
          Scans {formatCount(SCAN_COUNT)} keys at a time with SCAN. modulo never runs KEYS *.
          Read-only unless an admin allows writes.
        </p>
      </form>
      {scanError && (
        <Banner
          tone="bad"
          acts={
            <Btn size="sm" onClick={() => void scan(false)}>
              Retry
            </Btn>
          }
        >
          <b>Couldn't scan.</b> {scanError}
        </Banner>
      )}
      <div className="rk-grid">
        <div>
          <div className="rk-keys" role="listbox" aria-label="Keys">
            {keys.map((k) => (
              <button
                key={k}
                type="button"
                role="option"
                aria-selected={k === selected}
                className={k === selected ? "on" : ""}
                onClick={() => pick(k)}
              >
                <span className="mono">{k}</span>
                {meta[k]?.type && (
                  <span className="faint sm">
                    {" "}
                    {meta[k]?.type}
                    {meta[k]?.ttlMs !== undefined
                      ? ` · ${formatTtl(Math.round(meta[k].ttlMs / 1000))}`
                      : ""}
                  </span>
                )}
              </button>
            ))}
            {keys.length === 0 && !scanning && cursor !== null && (
              <p className="muted sm rk-none">
                No keys match {pattern || "*"}
                {type !== "all" ? ` of type ${type}` : ""}.
              </p>
            )}
          </div>
          <div className="pager">
            <span>
              Showing {formatCount(keys.length)} keys · scanned {formatCount(scanned)}
            </span>
            <span className="sp" />
            <Btn size="sm" disabled={!hasMore} loading={scanning} onClick={() => void scan(true)}>
              Scan more
            </Btn>
          </div>
        </div>
        <div className="card">
          {selected === null ? (
            <div className="card-b muted sm">Pick a key to see its value.</div>
          ) : (
            <>
              <div className="card-h">
                <h3 className="mono rk-keyname">{selected}</h3>
                {view?.type && <Tag>{view.type}</Tag>}
              </div>
              <div className="card-b rk-detail">
                {keyError && (
                  <Banner tone="bad">
                    <b>Couldn't read this key.</b> {keyError}
                  </Banner>
                )}
                {view && (
                  <>
                    <dl className="kv">
                      <dt>TTL</dt>
                      <dd>
                        {formatTtl(view.ttl)}
                        {view.ttl !== undefined && view.ttl >= 0 && (
                          <span className="faint mono"> ({formatCount(view.ttl)} s)</span>
                        )}
                      </dd>
                      {view.size !== undefined && (
                        <>
                          <dt>Size</dt>
                          {/* A string's size is bytes; a hash, set, list or stream's is its item count. */}
                          <dd>
                            {view.type === "string"
                              ? formatBytes(view.size)
                              : `${formatCount(view.size)} ${view.size === 1 ? "item" : "items"}`}
                          </dd>
                        </>
                      )}
                    </dl>
                    {view.value && (
                      <div>
                        <div className="label rk-lbl">Value</div>
                        <div className="valbox">
                          {view.value.v ?? <span className="faint">NULL</span>}
                        </div>
                        {view.value.b && <p className="faint sm">Binary value, shown as base64.</p>}
                        {view.value.t && <p className="faint sm">Cut at 8 KB.</p>}
                      </div>
                    )}
                    {view.items.length > 0 && (
                      <div>
                        <div className="rk-items">
                          <GridSheet
                            label="Items"
                            columns={itemGrid(view.items).columns}
                            rows={itemGrid(view.items).rows}
                            readOnly
                          />
                        </div>
                        {view.cursor && view.cursor !== "0" && (
                          <div className="pager">
                            <Btn size="sm" onClick={() => void loadKey(selected, true)}>
                              Load more
                            </Btn>
                          </div>
                        )}
                      </div>
                    )}
                  </>
                )}
                {writeError && (
                  <p className="sm note-bad" role="alert">
                    {writeError}
                  </p>
                )}
                <div className="row wrap">
                  <Btn
                    size="sm"
                    icon={<IconClock {...ico} />}
                    disabled={!writesOn}
                    title={writesOn ? undefined : writeBlockedHint}
                    onClick={() => setTtlOpen(true)}
                  >
                    Set TTL
                  </Btn>
                  <Btn
                    kind="danger"
                    size="sm"
                    icon={<IconTrash {...ico} />}
                    disabled={!writesOn}
                    title={writesOn ? undefined : writeBlockedHint}
                    onClick={() => setConfirmDel(true)}
                  >
                    Delete key
                  </Btn>
                  <span className="faint sm">
                    {writesOn ? "Writes are on for this page." : `${writeBlockedHint}.`}
                  </span>
                </div>
              </div>
            </>
          )}
        </div>
      </div>
      <p className="faint rk-foot">
        The key list shows names only. Pick a key to see its type, expiry and value.
      </p>
      <ConfirmWrite
        open={confirmDel}
        onOpenChange={setConfirmDel}
        title="Delete this key?"
        description={
          <>
            <span className="mono">{selected}</span> is removed from <b>{db}</b>. Any app that reads
            it gets nothing.
          </>
        }
        destructive={false}
        dbName={db}
        actionLabel="Delete key"
        busy={writeRun.state.phase === "running"}
        onConfirm={() => void del()}
      />
      <Modal
        open={ttlOpen}
        onOpenChange={setTtlOpen}
        title="Set expiry"
        description={
          <>
            When should <span className="mono">{selected}</span> expire?
          </>
        }
        footer={
          <>
            <Btn onClick={() => setTtlOpen(false)}>Cancel</Btn>
            <Btn onClick={() => void setTtl(null)} loading={writeRun.state.phase === "running"}>
              Remove expiry
            </Btn>
            <Btn
              kind="primary"
              disabled={!ttlValid}
              loading={writeRun.state.phase === "running"}
              onClick={() => void setTtl(ttlSeconds)}
            >
              Set TTL
            </Btn>
          </>
        }
      >
        <Field label="Seconds from now" hint="A whole number of at least 1.">
          <TextInput
            mono
            inputMode="numeric"
            value={ttlText}
            onChange={(e) => setTtlText(e.target.value)}
            error={!ttlValid}
          />
        </Field>
        {writeError && (
          <p className="sm note-bad" role="alert">
            {writeError}
          </p>
        )}
      </Modal>
    </div>
  );
}
