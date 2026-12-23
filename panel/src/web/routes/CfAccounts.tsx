import { IconAlertTriangle, IconBrandCloudflare, IconPlus, IconTrash } from "@tabler/icons-react";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { type ReactNode, useState } from "react";
import {
  ACCOUNT_ID_EXAMPLE,
  CfTokenHelp,
  permLine,
  TOKEN_PERMISSIONS,
} from "../components/CfTokenHelp";
import { Modal } from "../components/Dialog";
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
  Rise,
  TableSkeleton,
  Tag,
  TextInput,
} from "../components/ui";
import { useProjectAccess } from "../lib/access";
import { api, unwrap } from "../lib/api";
import { errorMessage } from "../lib/errors";
import { cfAccountsQuery } from "../lib/queries";
import { useTitle } from "../lib/title";

export type CfAccountRow = {
  id: string;
  name: string;
  accountIdLast4: string;
  status: string;
  error: string | null;
  tunnelName: string | null;
  zones: string[];
  domains: { hostname: string; app: string }[];
};

const COLS = ["Account", { h: "Zones", cls: "hide-m" }, "Status", { h: "", cls: "r" }];

const STATUS: Record<string, { cls: string; label: string }> = {
  connecting: { cls: "building", label: "Connecting" },
  connected: { cls: "ready", label: "Connected" },
  error: { cls: "failed", label: "Error" },
  disconnecting: { cls: "cancelled", label: "Disconnecting" },
};

function StatusPill({ status }: { status: string }) {
  const s = STATUS[status] ?? { cls: "queued", label: status };
  return (
    <span className={`st ${s.cls}`}>
      <i aria-hidden="true" />
      {s.label}
    </span>
  );
}

// Everything the screen lists, with no data fetching, so each state can be
// rendered on its own. The token never appears here: the API has no field for it.
export function CfAccountsView({
  accounts,
  loading,
  error,
  retry,
  perms,
  onReplace,
  onDisconnect,
  footer,
}: {
  accounts: CfAccountRow[] | undefined;
  loading: boolean;
  error: unknown;
  retry?: () => void;
  perms: { canManage: boolean; needs?: string };
  onReplace: (a: CfAccountRow) => void;
  onDisconnect: (a: CfAccountRow) => void;
  footer?: ReactNode;
}) {
  if (error) return <ErrorBanner error={error} retry={retry} />;
  if (loading || !accounts) return <TableSkeleton cols={COLS} />;
  if (accounts.length === 0) {
    return (
      <Empty
        icon={<IconBrandCloudflare {...ico} className="ico lg" />}
        title="No Cloudflare accounts"
        action={footer}
      >
        Connect one to use domains on your own Cloudflare account, including wildcards like
        *.example.com.
      </Empty>
    );
  }
  return (
    <Rise i={1}>
      <div className="pg-sec first">
        <span className="label">accounts</span>
      </div>
      <ul className="pg-panel" aria-label="Cloudflare accounts">
        {accounts.map((a) => (
          <li key={a.id} className="pg-row cf">
            <div className="pg-cf-id">
              <div className="pg-cf-name">
                <IconBrandCloudflare {...ico} />
                <b>{a.name}</b>
                <span className="pg-sm">…{a.accountIdLast4}</span>
              </div>
              {a.status === "error" && a.error && (
                <div style={{ marginTop: 8 }}>
                  <Banner tone="bad" icon={<IconAlertTriangle {...ico} />}>
                    {a.error}
                  </Banner>
                  <p className="muted sm" style={{ marginTop: 6 }}>
                    The token needs: {TOKEN_PERMISSIONS.map(permLine).join(", ")}. Click Replace
                    token for the steps.
                  </p>
                </div>
              )}
            </div>
            <div className="pg-cf-zones">
              {a.zones.length === 0 ? (
                <span className="mono muted">none yet</span>
              ) : (
                <span className="mono muted" title={a.zones.join(", ")}>
                  {a.zones.slice(0, 3).join(", ")}
                  {a.zones.length > 3 && ` +${a.zones.length - 3} more`}
                </span>
              )}
            </div>
            <StatusPill status={a.status} />
            <span className="cell-act">
              <Gated allowed={perms.canManage} needs={perms.needs}>
                <Btn
                  size="sm"
                  disabled={!perms.canManage || a.status === "disconnecting"}
                  onClick={() => onReplace(a)}
                  aria-label={`Replace the token of ${a.name}`}
                >
                  Replace token
                </Btn>
                <Btn
                  kind="ghost"
                  size="sm"
                  disabled={!perms.canManage || a.status === "disconnecting"}
                  onClick={() => onDisconnect(a)}
                  aria-label={`Disconnect ${a.name}`}
                >
                  Disconnect
                </Btn>
              </Gated>
            </span>
          </li>
        ))}
      </ul>
    </Rise>
  );
}

export function CfAccounts({ slug }: { slug: string }) {
  useTitle("Cloudflare accounts");
  const access = useProjectAccess(slug);
  const qc = useQueryClient();
  const toast = useToast();
  const list = useQuery(cfAccountsQuery(slug));
  const canManage = access.can("cloudflare.manage");
  const needs = access.needs("cloudflare.manage");

  const [connecting, setConnecting] = useState(false);
  const [name, setName] = useState("");
  const [accountId, setAccountId] = useState("");
  const [token, setToken] = useState("");
  const [replacing, setReplacing] = useState<CfAccountRow | null>(null);
  const [newToken, setNewToken] = useState("");
  const [disconnecting, setDisconnecting] = useState<CfAccountRow | null>(null);
  const [typed, setTyped] = useState("");

  const refresh = () =>
    qc.invalidateQueries({ queryKey: ["project", slug, "cloudflare-accounts"] });

  const connect = useMutation({
    mutationFn: () =>
      unwrap(
        api.projects[":slug"]["cloudflare-accounts"].$post({
          param: { slug },
          json: {
            name: name.trim(),
            accountId: accountId.trim().toLowerCase(),
            token: token.trim(),
          },
        }),
      ),
    onSuccess: async () => {
      toast("Connecting. modulo is checking the token.");
      setConnecting(false);
      setToken("");
      await refresh();
    },
  });
  const replace = useMutation({
    mutationFn: (id: string) =>
      unwrap(
        api.projects[":slug"]["cloudflare-accounts"][":id"].$patch({
          param: { slug, id },
          json: { token: newToken.trim() },
        }),
      ),
    onSuccess: async () => {
      toast("Token replaced. modulo is checking it.");
      setReplacing(null);
      setNewToken("");
      await refresh();
    },
  });
  const disconnect = useMutation({
    mutationFn: (a: CfAccountRow) =>
      unwrap(
        api.projects[":slug"]["cloudflare-accounts"][":id"].$delete({
          param: { slug, id: a.id },
          json: { confirm: typed },
        }),
      ),
    onSuccess: async () => {
      toast("Disconnecting");
      setDisconnecting(null);
      setTyped("");
      await refresh();
    },
  });

  const openConnect = () => {
    connect.reset();
    setName("");
    setAccountId("");
    setToken("");
    setConnecting(true);
  };

  const connectBtn = (
    <Gated allowed={canManage} needs={needs}>
      <Btn kind="primary" icon={<IconPlus {...ico} />} disabled={!canManage} onClick={openConnect}>
        Connect account
      </Btn>
    </Gated>
  );

  const idTrim = accountId.trim().toLowerCase();
  const idIsExample = idTrim === ACCOUNT_ID_EXAMPLE;
  const idOk = /^[0-9a-f]{32}$/.test(idTrim) && !idIsExample;
  const idBad = idTrim.length > 0 && !idOk;
  const tokenOk = token.trim().length >= 20 && !/\s/.test(token.trim());

  return (
    <div className="pg">
      <PageHeader
        label="tunnel · dns"
        title="Cloudflare"
        sub="For domains you manage on Cloudflare, including wildcards. Tokens are write-only."
        acts={connectBtn}
      />
      <CfAccountsView
        accounts={list.data?.accounts as CfAccountRow[] | undefined}
        loading={list.isPending}
        error={list.error}
        retry={() => void list.refetch()}
        perms={{ canManage, needs }}
        onReplace={(a) => {
          replace.reset();
          setNewToken("");
          setReplacing(a);
        }}
        onDisconnect={(a) => {
          disconnect.reset();
          setTyped("");
          setDisconnecting(a);
        }}
        footer={connectBtn}
      />

      <Modal
        wide
        open={connecting}
        onOpenChange={setConnecting}
        title="Connect a Cloudflare account"
        description="Make an API token in Cloudflare, then paste it here with your Account ID."
        footer={
          <>
            <Btn onClick={() => setConnecting(false)}>Cancel</Btn>
            <Btn
              kind="primary"
              loading={connect.isPending}
              disabled={!name.trim() || !idOk || !tokenOk}
              onClick={() => connect.mutate()}
            >
              Verify and connect
            </Btn>
          </>
        }
      >
        <div className="cfgrid">
          <CfTokenHelp />
          <div className="stack cfform" style={{ gap: 14 }}>
            <Field label="Name" hint="Only for you, to tell accounts apart.">
              <TextInput value={name} maxLength={100} onChange={(e) => setName(e.target.value)} />
            </Field>
            <Field
              label="Account ID"
              error={idBad}
              hint={
                idIsExample
                  ? "That is the made-up example. Paste your own Account ID."
                  : idBad
                    ? "An Account ID is 32 letters and digits (0 to 9, a to f)."
                    : "32 letters and digits. Steps on how to find it are on the left."
              }
            >
              <TextInput
                mono
                value={accountId}
                error={idBad}
                autoComplete="off"
                spellCheck={false}
                placeholder="32 letters and digits"
                onChange={(e) => setAccountId(e.target.value)}
              />
            </Field>
            <Field label="API token" hint="Write-only. It is never shown again.">
              <TextInput
                mono
                type="password"
                value={token}
                autoComplete="off"
                spellCheck={false}
                placeholder="Paste the token"
                onChange={(e) => setToken(e.target.value)}
              />
            </Field>
            {connect.error && <Banner tone="bad">{errorMessage(connect.error)}</Banner>}
          </div>
        </div>
      </Modal>

      <Modal
        wide
        open={!!replacing}
        onOpenChange={(o) => !o && setReplacing(null)}
        title={`Replace the token of ${replacing?.name ?? ""}`}
        description="Use a token with the same permissions. modulo checks it again and keeps your domains."
        footer={
          <>
            <Btn onClick={() => setReplacing(null)}>Cancel</Btn>
            <Btn
              kind="primary"
              loading={replace.isPending}
              disabled={newToken.trim().length < 20 || /\s/.test(newToken.trim())}
              onClick={() => replacing && replace.mutate(replacing.id)}
            >
              Replace token
            </Btn>
          </>
        }
      >
        <div className="cfgrid">
          <CfTokenHelp withAccountId={false} />
          <div className="stack cfform" style={{ gap: 14 }}>
            <Field label="New API token" hint="Write-only. It is never shown again.">
              <TextInput
                mono
                type="password"
                value={newToken}
                autoComplete="off"
                spellCheck={false}
                placeholder="Paste the token"
                onChange={(e) => setNewToken(e.target.value)}
              />
            </Field>
            {replace.error && <Banner tone="bad">{errorMessage(replace.error)}</Banner>}
          </div>
        </div>
      </Modal>

      <Modal
        open={!!disconnecting}
        onOpenChange={(o) => !o && setDisconnecting(null)}
        title={`Disconnect ${disconnecting?.name ?? ""}?`}
        description="modulo removes everything it made in this Cloudflare account: the DNS records, the tunnel and the connector. Your zones and other records are not touched."
        footer={
          <>
            <Btn onClick={() => setDisconnecting(null)}>Cancel</Btn>
            <Btn
              kind="danger"
              icon={<IconTrash {...ico} />}
              loading={disconnect.isPending}
              disabled={typed !== disconnecting?.name}
              onClick={() => disconnecting && disconnect.mutate(disconnecting)}
            >
              Disconnect
            </Btn>
          </>
        }
      >
        <div className="stack" style={{ gap: 14 }}>
          {disconnecting && disconnecting.domains.length > 0 ? (
            <Banner tone="run" icon={<IconAlertTriangle {...ico} />}>
              <div>
                <b>These domains stop working and are removed:</b>
                <ul style={{ margin: "6px 0 0", paddingLeft: 18 }}>
                  {disconnecting.domains.map((d) => (
                    <li key={d.hostname}>
                      <span className="mono">{d.hostname}</span> <Tag>{d.app}</Tag>
                    </li>
                  ))}
                </ul>
              </div>
            </Banner>
          ) : (
            <p className="muted sm">No domains use this account.</p>
          )}
          <Field label={`Type ${disconnecting?.name ?? ""} to confirm`}>
            <TextInput
              mono
              value={typed}
              autoComplete="off"
              onChange={(e) => setTyped(e.target.value)}
            />
          </Field>
          {disconnect.error && <Banner tone="bad">{errorMessage(disconnect.error)}</Banner>}
        </div>
      </Modal>
    </div>
  );
}
