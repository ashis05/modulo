import {
  IconAlertTriangle,
  IconKey,
  IconPlayerPlay,
  IconPlug,
  IconRefresh,
  IconUserMinus,
  IconX,
} from "@tabler/icons-react";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { useEffect, useState } from "react";
import { ConnectDialog } from "../components/ConnectDialog";
import { defaultPort, windowIsOpen } from "../components/ConnectTools";
import { DbAccessList } from "../components/DbAccessList";
import { DbToolsHelp } from "../components/DbToolsHelp";
import { Gated } from "../components/Gated";
import { useToast } from "../components/Toast";
import {
  Banner,
  Btn,
  Empty,
  ErrorBanner,
  Field,
  ico,
  PageHeader,
  Skeleton,
  Tag,
} from "../components/ui";
import { useProjectAccess } from "../lib/access";
import { widthPct } from "../lib/cssom";
import {
  type AccessWindowView,
  accessErrorMessage,
  type DbAccessState,
  dbAccessApi,
  dbAccessQuery,
  useRefetchWhile,
} from "../lib/queries";
import "../styles/connect.css";

// The Connect tab: desktop access to a database.

const DURATIONS = [
  { min: 15, label: "15 min" },
  { min: 60, label: "1 hour" },
  { min: 240, label: "4 hours" },
  { min: 480, label: "8 hours" },
  { min: 1440, label: "24 hours" },
] as const;

function useNow(active: boolean): number {
  const [now, setNow] = useState(() => Date.now());
  useEffect(() => {
    if (!active) return;
    const t = setInterval(() => setNow(Date.now()), 1000);
    return () => clearInterval(t);
  }, [active]);
  return now;
}

export function leftLabel(ms: number): string {
  if (ms <= 0) return "ended";
  const s = Math.ceil(ms / 1000);
  const h = Math.floor(s / 3600);
  const m = Math.floor((s % 3600) / 60);
  if (h > 0) return `${h} h ${String(m).padStart(2, "0")} min left`;
  if (m > 0) return `${m} min left`;
  return `${s} s left`;
}

export function endLabel(iso: string, now = new Date()): string {
  const d = new Date(iso);
  const t = d.toLocaleTimeString("en", { hour: "2-digit", minute: "2-digit" });
  return d.toDateString() === now.toDateString()
    ? `${t} today`
    : `${t} on ${d.toLocaleDateString("en", { month: "short", day: "numeric" })}`;
}

function WindowCard({
  w,
  now,
  closing,
  onClose,
}: {
  w: AccessWindowView;
  now: number;
  closing: boolean;
  onClose: () => void;
}) {
  const ends = new Date(w.expires_at).getTime();
  const left = ends - now;
  const total = Math.max(1, ends - new Date(w.opened_at ?? now).getTime());
  const pct = Math.max(0, Math.min(100, (left / total) * 100));
  const opening = w.status === "requested";
  return (
    <div className="card cx-card">
      <div className="card-h">
        <span className="stepn">1</span>
        <h3>Access window</h3>
        <span className={opening ? "st building" : "st ready"}>
          <i aria-hidden="true" />
          {opening ? "opening" : "open"}
        </span>
        <span className="sp" />
        <Btn size="sm" icon={<IconX {...ico} />} loading={closing} onClick={onClose}>
          Close now
        </Btn>
      </div>
      <div className="card-b stack cx-body">
        {opening ? (
          <p className="muted sm">Opening your window. This takes a few seconds.</p>
        ) : (
          <div>
            <div className="timeleft">{leftLabel(left)}</div>
            <div className={`bar-m cx-bar${pct < 10 ? " bad" : pct < 25 ? " warn" : ""}`}>
              <i ref={widthPct(pct)} />
            </div>
          </div>
        )}
        <div className="sm">
          Ends at <b>{endLabel(w.expires_at)}</b>.
        </div>
        <Banner tone="run" icon={<IconAlertTriangle {...ico} />}>
          <span className="sm">
            When the window ends, your desktop tool only says <b>"connection to server was lost"</b>
            . Open a new window to keep working.
          </span>
        </Banner>
      </div>
    </div>
  );
}

export function DatabaseConnect({
  slug,
  db,
  kind,
}: {
  slug: string;
  db: string;
  kind: "postgres" | "redis";
}) {
  const access = useProjectAccess(slug);
  const q = useQuery(dbAccessQuery(slug, db));
  const qc = useQueryClient();
  const toast = useToast();
  const [ttl, setTtl] = useState(60);
  const [dialog, setDialog] = useState<null | "create" | "regenerate">(null);
  // Set when a DELETE was accepted (202): poll until the state really changes.
  const [closingId, setClosingId] = useState<string | null>(null);
  const [removing, setRemoving] = useState(false);
  const refresh = () => qc.invalidateQueries({ queryKey: dbAccessQuery(slug, db).queryKey });

  const open = useMutation({
    mutationFn: () => dbAccessApi.openWindow(slug, db, ttl),
    onSuccess: () => {
      toast(`Access open for ${DURATIONS.find((d) => d.min === ttl)?.label ?? `${ttl} min`}`);
      return refresh();
    },
  });
  const close = useMutation({
    mutationFn: (wid: string) => dbAccessApi.closeWindow(slug, db, wid),
    onMutate: (wid: string) => setClosingId(wid),
    onSuccess: () => {
      toast("Closing the window. Live sessions end.");
      return refresh();
    },
  });
  const removeMine = useMutation({
    mutationFn: () => dbAccessApi.deleteLogin(slug, db),
    onMutate: () => setRemoving(true),
    onSuccess: () => {
      toast("Removing your login");
      return refresh();
    },
  });

  const stillOpen =
    closingId !== null &&
    q.data?.window?.id === closingId &&
    (q.data.window.status === "open" || q.data.window.status === "requested");
  const stillThere = removing && !!q.data?.login;
  useRefetchWhile(slug, db, stillOpen || stillThere);
  const loginGone = !!q.data && !q.data.login;
  useEffect(() => {
    if (loginGone) setRemoving(false);
  }, [loginGone]);
  const now = useNow(q.data?.window?.status === "open");

  const head = <PageHeader label={`${db} · desktop access`} title="Connect" />;
  if (q.isError) {
    return (
      <div className="db-page cx">
        {head}
        <ErrorBanner error={q.error} retry={() => q.refetch()} />
      </div>
    );
  }
  if (q.isPending || access.loading) {
    return (
      <div className="db-page cx">
        {head}
        <Skeleton w="40%" h={20} />
        <Skeleton w="100%" h={140} mt={14} />
      </div>
    );
  }
  const s: DbAccessState = q.data;
  if (!s.desktop_configured || !s.host) {
    return (
      <div className="db-page cx">
        {head}
        <Empty
          icon={<IconPlug {...ico} className="ico lg" />}
          title="Desktop access is not configured"
        >
          An admin of the modulo server has to set it up before desktop tools can connect.
        </Empty>
      </div>
    );
  }

  const canWrite = access.can("database.connect_write");
  const canRead = access.can("database.connect_read");
  const login = s.login;
  const win =
    s.window && (s.window.status === "open" || s.window.status === "requested") ? s.window : null;
  const port = s.local_port_hint || defaultPort(kind);
  const database = s.kind === "postgres" ? "app" : "";
  const err = open.error ?? close.error ?? removeMine.error;

  return (
    <div className="db-page cx">
      <PageHeader
        label={`${db} · desktop access`}
        title="Connect"
        sub={
          <span>
            Browse here, or use a desktop tool such as{" "}
            {kind === "redis" ? "redis-cli" : "DBeaver or psql"}. You get a personal login with its
            own password. It's separate from the app's.
          </span>
        }
      />

      {err && (
        <div className="cx-err">
          <Banner tone="bad">{accessErrorMessage(err)}</Banner>
        </div>
      )}

      <div className="stack cx-stack">
        {!login || login.status === "revoked" ? (
          <div className="card">
            <div className="card-h">
              <IconKey {...ico} />
              <h3>Create your login</h3>
            </div>
            <div className="card-b stack">
              <p className="muted sm">
                Your login works only while you have an access window open. modulo stores a one-way
                check value, never the password. You need a login before you can follow the guide
                below.
              </p>
              <div className="row">
                <Gated allowed={canRead} needs={access.needs("database.connect_read")}>
                  <Btn
                    kind="primary"
                    icon={<IconKey {...ico} />}
                    disabled={!canRead}
                    onClick={() => setDialog("create")}
                  >
                    Create login
                  </Btn>
                </Gated>
              </div>
            </div>
          </div>
        ) : (
          <div className="card">
            <div className="card-b row cx-login">
              <div className="row">
                <IconKey {...ico} />
                <b>Your login</b>
                <span className="mono muted">{login.role_name}</span>
                <Tag>{login.access}</Tag>
                {login.status === "pending" && <span className="muted sm">setting up...</span>}
              </div>
              <span className="sp" />
              <Btn
                size="sm"
                icon={<IconRefresh {...ico} />}
                disabled={login.status === "pending"}
                onClick={() => setDialog("regenerate")}
              >
                Regenerate password
              </Btn>
              <Btn
                kind="ghost"
                size="sm"
                icon={<IconUserMinus {...ico} />}
                loading={removeMine.isPending}
                onClick={() => removeMine.mutate()}
              >
                Remove my login
              </Btn>
            </div>
          </div>
        )}

        {login?.status === "failed" && (
          <Banner tone="bad">
            Setting up your login failed. Press Regenerate password to try again.
          </Banner>
        )}

        {login?.status === "ready" &&
          (win ? (
            <WindowCard
              w={win}
              now={now}
              closing={close.isPending}
              onClose={() => close.mutate(win.id)}
            />
          ) : (
            <div className="card cx-card">
              <div className="card-h">
                <span className="stepn">1</span>
                <h3>Access window</h3>
                <span className="st queued">
                  <i aria-hidden="true" />
                  closed
                </span>
              </div>
              <div className="card-b stack cx-body">
                {s.window?.status === "failed" && (
                  <Banner tone="bad">
                    <b>The access window could not be opened.</b> Nothing is open, so the tunnel
                    would only fail with "websocket: bad handshake". Your login and its password are
                    unchanged. Press Open access to try again.
                  </Banner>
                )}
                <p className="muted sm">
                  Your login only works while a window is open. Pick how long.
                </p>
                <Field label="Open for" hint="1 hour by default. 24 hours at most.">
                  <div className="seg tool-seg">
                    {DURATIONS.map((d) => (
                      <button
                        key={d.min}
                        type="button"
                        aria-pressed={d.min === ttl}
                        className={d.min === ttl ? "on" : undefined}
                        onClick={() => setTtl(d.min)}
                      >
                        {d.label}
                      </button>
                    ))}
                  </div>
                </Field>
                <div className="row">
                  <Btn
                    kind="primary"
                    icon={<IconPlayerPlay {...ico} />}
                    loading={open.isPending}
                    onClick={() => open.mutate()}
                  >
                    Open access
                  </Btn>
                </div>
              </div>
            </div>
          ))}

        <div className="card">
          <div className="card-h">
            <span className="stepn">2</span>
            <h3>Step by step: connect a desktop tool</h3>
          </div>
          <div className="card-b">
            <DbToolsHelp
              kind={kind}
              email={s.email}
              gatewayHost={s.host}
              port={port}
              user={login?.role_name ?? "ix_xxxxxxxxxxxx"}
              database={database}
              windowOpen={windowIsOpen(win)}
            />
          </div>
        </div>
      </div>

      <DbAccessList slug={slug} db={db} state={s} />

      <ConnectDialog
        open={dialog !== null}
        onOpenChange={(o) => {
          if (!o) {
            setDialog(null);
            void refresh();
          }
        }}
        slug={slug}
        db={db}
        kind={kind}
        database={database}
        port={port}
        mode={dialog ?? "create"}
        currentAccess={login?.access}
        roleName={login?.role_name}
        canWrite={canWrite}
        writeNeeds={access.needs("database.connect_write")}
      />
    </div>
  );
}
