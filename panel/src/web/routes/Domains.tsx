import { ONE_APP_ONLY } from "@shared/domain-copy";
import { IconPlus, IconTrash } from "@tabler/icons-react";
import { queryOptions, useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { Link } from "@tanstack/react-router";
import { type ReactNode, useState } from "react";
import { ApBan, ApEmpty, ApTable, ApTableSkeleton } from "../components/ApUi";
import { Modal } from "../components/Dialog";
import { type DnsRecord, DnsRecords } from "../components/DnsRecords";
import { DomainRedirect, PrimaryAction, PrimaryBadge } from "../components/DomainRedirect";
import { Gated } from "../components/Gated";
import { useToast } from "../components/Toast";
import { Banner, Btn, ErrorBanner, Field, ico, PageHeader, TextInput } from "../components/ui";
import { useProjectAccess } from "../lib/access";
import { api, unwrap } from "../lib/api";
import { checkHostname, isBusy, needsRecords, statusFor } from "../lib/domains";
import { errorMessage } from "../lib/errors";
import { useTitle } from "../lib/title";

export type DomainRow = {
  id: string;
  hostname: string;
  mode: string;
  status: string;
  verificationStatus: string | null;
  sslStatus: string | null;
  records: DnsRecord[];
  error: string | null;
  lastCheckedAt: string | Date | null;
  deadlineAt: string | Date;
  isPrimary: boolean;
};

export type DomainsData = {
  domains: DomainRow[];
  redirectToPrimary: boolean;
  // Connected Cloudflare accounts of the project (names only).
  accounts: { id: string; name: string }[];
  used: number;
  limit: number;
  baseDomain: string;
  defaultHostname: string;
  cloudflareConfigured: boolean;
};

export const domainsQuery = (slug: string, app: string) =>
  queryOptions({
    queryKey: ["project", slug, "apps", app, "domains"],
    queryFn: () =>
      unwrap(api.projects[":slug"].apps[":app"].domains.$get({ param: { slug, app } })),
    // The agent is working on a pending or removing row: watch it.
    refetchInterval: (q) => (q.state.data?.domains.some((d) => isBusy(d.status)) ? 5000 : false),
  });

type Perms = { canManage: boolean; needs?: string };

function StatusPill({ status, records }: { status: string; records: number }) {
  const s = statusFor(status, records);
  return (
    <span className={`st ${s.cls}`}>
      <i aria-hidden="true" />
      {s.label}
    </span>
  );
}

// Everything the screen shows, with no data fetching, so each state can be
// rendered on its own (loading, empty, waiting, failed, disabled, viewer).
export function DomainsView({
  data,
  loading,
  error,
  retry,
  perms,
  adding,
  onRemove,
  onCheck,
  checkingId,
  checkError,
  primary,
}: {
  data: DomainsData | undefined;
  loading: boolean;
  error: unknown;
  retry?: () => void;
  perms: Perms;
  adding?: ReactNode;
  onRemove: (d: DomainRow) => void;
  onCheck: (d: DomainRow) => void;
  checkingId?: string | null;
  checkError?: string | null;
  primary?: {
    busy?: boolean;
    onMake: (d: DomainRow) => void;
    onClear: (d: DomainRow) => void;
    onToggleRedirect: (enabled: boolean) => void;
  };
}) {
  const COLS = [
    { h: "Domain", cls: "grow" },
    "Status",
    { h: "Type", cls: "hide-m" },
    { h: "", cls: "r" },
  ];
  const chip = (t: string) => <span className="ap-chip">{t}</span>;
  const custom = data?.domains ?? [];
  const noToken = data && !data.cloudflareConfigured;
  // Mode 1 rows wait for the user's DNS records; a failed Mode 2 row only has a reason.
  const open = custom.filter((d) => d.mode !== "account" && needsRecords(d.status));
  const failedAccount = custom.filter((d) => d.mode === "account" && d.status === "failed");
  return (
    <>
      {noToken && (
        <ApBan tone="warn">
          <b className="font-medium">Custom domains are turned off.</b> modulo has no Cloudflare
          token configured yet, so it can't issue certificates for other people's domains. Ask the
          platform admin to finish the Cloudflare setup.
        </ApBan>
      )}
      {error ? (
        <ErrorBanner error={error} retry={retry} />
      ) : loading || !data ? (
        <ApTableSkeleton cols={COLS} />
      ) : (
        <>
          <div className="rise ap-i1">
            <ApTable cols={COLS} label="Domains">
              <tr>
                <td>
                  <span className="ap-mono">{data.defaultHostname}</span>
                </td>
                <td>
                  <StatusPill status="active" records={1} />
                </td>
                <td className="hide-m">{chip("default")}</td>
                <td className="r" />
              </tr>
              {custom.map((d) => (
                <tr key={d.id}>
                  <td className="key">
                    <span className="ap-mono">{d.hostname}</span>
                    {d.isPrimary && (
                      <>
                        {" "}
                        <PrimaryBadge />
                      </>
                    )}
                  </td>
                  <td>
                    <StatusPill status={d.status} records={d.records.length} />
                  </td>
                  <td className="hide-m">
                    {chip(d.mode === "account" ? "your Cloudflare" : "any DNS")}
                  </td>
                  <td className="r">
                    <PrimaryAction
                      domain={d}
                      canManage={perms.canManage}
                      needs={perms.needs}
                      busy={primary?.busy}
                      onMake={() => primary?.onMake(d)}
                      onClear={() => primary?.onClear(d)}
                    />
                    <Gated allowed={perms.canManage} needs={perms.needs}>
                      <Btn
                        kind="ghost"
                        size="sm"
                        icon={<IconTrash {...ico} />}
                        disabled={!perms.canManage || d.status === "removing"}
                        aria-label={`Remove ${d.hostname}`}
                        onClick={() => onRemove(d)}
                      >
                        Remove
                      </Btn>
                    </Gated>
                  </td>
                </tr>
              ))}
            </ApTable>
          </div>
          <DomainRedirect
            defaultHostname={data.defaultHostname}
            primaryHostname={custom.find((d) => d.isPrimary)?.hostname ?? null}
            enabled={data.redirectToPrimary}
            canManage={perms.canManage}
            needs={perms.needs}
            busy={primary?.busy}
            onToggle={primary?.onToggleRedirect}
          />
          {custom.length === 0 && (
            <div className="ap-after-card">
              <ApEmpty title="No custom domains yet">
                Your app is reachable at {data.defaultHostname}. Add your own domain to serve it
                from there too.
              </ApEmpty>
            </div>
          )}
          {open.map((d) => (
            <DnsRecords
              key={d.id}
              hostname={d.hostname}
              status={d.status}
              records={d.records}
              error={d.error}
              lastCheckedAt={d.lastCheckedAt}
              canCheck={perms.canManage}
              needs={perms.needs}
              checking={checkingId === d.id}
              onCheck={() => onCheck(d)}
            />
          ))}
          {failedAccount.map((d) => (
            <div key={d.id} className="ap-after-card">
              <ApBan tone="bad">
                <b className="ap-mono font-medium">{d.hostname}</b> could not be set up.{" "}
                {d.error ?? "Remove it and try again."}
              </ApBan>
            </div>
          ))}
          {checkError && (
            <div className="ap-after-card">
              <ApBan tone="bad">{checkError}</ApBan>
            </div>
          )}
          <p className="ap-note">
            {ONE_APP_ONLY}
            {perms.canManage && (
              <>
                {" "}
                <span data-testid="usage">
                  {data.used} of {data.limit} hostnames used.
                </span>
              </>
            )}
          </p>
        </>
      )}
      {adding}
    </>
  );
}

export function Domains({ slug, app }: { slug: string; app: string }) {
  useTitle("Domains");
  const access = useProjectAccess(slug);
  const qc = useQueryClient();
  const toast = useToast();
  const list = useQuery(domainsQuery(slug, app));
  const canManage = access.can("domain.manage");
  const needs = access.needs("domain.manage");

  const [adding, setAdding] = useState(false);
  const [typed, setTyped] = useState("");
  const [mode, setMode] = useState<"saas" | "account">("saas");
  const [accountId, setAccountId] = useState("");
  const [removing, setRemoving] = useState<DomainRow | null>(null);

  const refresh = () =>
    qc.invalidateQueries({ queryKey: ["project", slug, "apps", app, "domains"] });

  const add = useMutation({
    mutationFn: (hostname: string) =>
      unwrap(
        api.projects[":slug"].apps[":app"].domains.$post({
          param: { slug, app },
          json:
            mode === "account"
              ? { hostname, mode, cfAccountId: accountId }
              : { hostname, mode: "saas" },
        }),
      ),
    onSuccess: async (_o, hostname) => {
      toast(
        mode === "account"
          ? `${hostname} added. modulo is setting up its DNS.`
          : `${hostname} added. Now add its DNS records.`,
      );
      setAdding(false);
      setTyped("");
      await refresh();
    },
  });
  const check = useMutation({
    mutationFn: (id: string) =>
      unwrap(
        api.projects[":slug"].apps[":app"].domains[":id"].check.$post({
          param: { slug, app, id },
        }),
      ),
    onSuccess: async () => {
      toast("Check queued");
      await refresh();
    },
  });
  const remove = useMutation({
    mutationFn: (id: string) =>
      unwrap(
        api.projects[":slug"].apps[":app"].domains[":id"].$delete({ param: { slug, app, id } }),
      ),
    onSuccess: async () => {
      toast("Removing the domain");
      setRemoving(null);
      await refresh();
    },
  });

  const makePrimary = useMutation({
    mutationFn: (id: string) =>
      unwrap(
        api.projects[":slug"].apps[":app"].domains[":id"].primary.$put({
          param: { slug, app, id },
        }),
      ),
    onSuccess: async () => {
      toast("Primary domain set");
      await refresh();
    },
  });
  const clearPrimary = useMutation({
    mutationFn: (id: string) =>
      unwrap(
        api.projects[":slug"].apps[":app"].domains[":id"].primary.$delete({
          param: { slug, app, id },
        }),
      ),
    onSuccess: async () => {
      toast("Primary domain cleared");
      await refresh();
    },
  });
  const setRedirect = useMutation({
    mutationFn: (enabled: boolean) =>
      unwrap(
        api.projects[":slug"].apps[":app"]["domains-redirect"].$put({
          param: { slug, app },
          json: { enabled },
        }),
      ),
    onSuccess: async () => {
      toast("Redirect updated");
      await refresh();
    },
  });
  const primaryError = makePrimary.error ?? clearPrimary.error ?? setRedirect.error;

  const base = list.data?.baseDomain ?? "";
  const accounts = list.data?.accounts ?? [];
  const result = checkHostname(typed, base, mode);
  // Mode 1 needs the platform token; Mode 2 does not, only a connected account.
  const disabled = list.data && !list.data.cloudflareConfigured && accounts.length === 0;
  const atLimit = list.data ? list.data.used >= list.data.limit : false;

  const openAdd = () => {
    add.reset();
    setTyped("");
    setMode("saas");
    setAccountId(accounts[0]?.id ?? "");
    setAdding(true);
  };

  const form = adding && (
    <div className="rise ap-i1">
      <div className="ap-card ap-fs ap-form">
        <form
          className="ap-form-stack"
          onSubmit={(e) => {
            e.preventDefault();
            if (result.hostname) add.mutate(result.hostname);
          }}
        >
          <Field label="Domain" hint={result.problem ?? undefined} error={!!result.problem}>
            <TextInput
              mono
              autoFocus
              value={typed}
              placeholder="www.example.com"
              autoComplete="off"
              spellCheck={false}
              error={!!result.problem}
              onChange={(e) => {
                setTyped(e.target.value);
                add.reset();
              }}
            />
          </Field>
          {result.warnings.map((w) => (
            <ApBan key={w} tone="warn">
              {w}
            </ApBan>
          ))}
          <fieldset className="ap-fieldset">
            <legend className="ap-sm ap-legend">How is its DNS managed?</legend>
            <label className="ap-radio">
              <input
                type="radio"
                name="mode"
                checked={mode === "saas"}
                disabled={!!list.data && !list.data.cloudflareConfigured}
                onChange={() => setMode("saas")}
              />{" "}
              Any DNS provider
            </label>
            <p className="ap-sm ap-radio-hint">
              No token needed. You add one CNAME record at your DNS provider.
            </p>
            <label className={`ap-radio${accounts.length === 0 ? " off" : ""}`}>
              <input
                type="radio"
                name="mode"
                checked={mode === "account"}
                disabled={accounts.length === 0}
                onChange={() => {
                  setMode("account");
                  setAccountId((cur) => cur || accounts[0]?.id || "");
                }}
              />{" "}
              My connected Cloudflare account
            </label>
            <p className="ap-sm ap-radio-hint">
              Needs a Cloudflare API token.{" "}
              {access.can("cloudflare.manage") ? (
                <Link to="/projects/$slug/cloudflare" params={{ slug }} className="ap-link">
                  {accounts.length === 0
                    ? "Connect an account first: the steps show how to get the token."
                    : "How to get the token"}
                </Link>
              ) : (
                "Ask a project admin to connect an account."
              )}
            </p>
            {mode === "account" && accounts.length > 1 && (
              <select
                className="ap-select"
                aria-label="Cloudflare account"
                value={accountId}
                onChange={(e) => setAccountId(e.target.value)}
              >
                {accounts.map((a) => (
                  <option key={a.id} value={a.id}>
                    {a.name}
                  </option>
                ))}
              </select>
            )}
          </fieldset>
          <p className="ap-sm">{ONE_APP_ONLY}</p>
          {add.error && <Banner tone="bad">{errorMessage(add.error)}</Banner>}
          <div className="ap-sf-flat">
            <Btn
              kind="primary"
              type="submit"
              loading={add.isPending}
              disabled={!result.hostname || (mode === "account" && !accountId)}
            >
              Add domain
            </Btn>
            <Btn kind="ghost" onClick={() => setAdding(false)}>
              Cancel
            </Btn>
          </div>
        </form>
      </div>
    </div>
  );

  return (
    <>
      <PageHeader
        label="routes come from the database"
        title="Domains"
        sub={<span>A hostname belongs to exactly one app, platform-wide.</span>}
        acts={
          <Gated allowed={canManage && !disabled && !atLimit} needs={canManage ? undefined : needs}>
            <Btn
              kind="primary"
              icon={<IconPlus {...ico} />}
              disabled={!canManage || !!disabled || atLimit}
              onClick={openAdd}
            >
              Add domain
            </Btn>
          </Gated>
        }
      />
      <DomainsView
        data={list.data as DomainsData | undefined}
        loading={list.isPending}
        error={list.error}
        retry={() => void list.refetch()}
        perms={{ canManage, needs }}
        adding={form}
        onRemove={(d) => {
          remove.reset();
          setRemoving(d);
        }}
        onCheck={(d) => check.mutate(d.id)}
        checkingId={check.isPending ? check.variables : null}
        checkError={
          check.error ? errorMessage(check.error) : primaryError ? errorMessage(primaryError) : null
        }
        primary={{
          busy: makePrimary.isPending || clearPrimary.isPending || setRedirect.isPending,
          onMake: (d) => makePrimary.mutate(d.id),
          onClear: (d) => clearPrimary.mutate(d.id),
          onToggleRedirect: (enabled) => setRedirect.mutate(enabled),
        }}
      />
      {atLimit && canManage && (
        <p className="ap-note">
          The platform's limit of {list.data?.limit} custom hostnames is reached.
        </p>
      )}
      <Modal
        open={!!removing}
        onOpenChange={(o) => !o && setRemoving(null)}
        title={`Remove ${removing?.hostname ?? ""}?`}
        description={
          removing?.mode === "account"
            ? "The app stops answering on this name and it is released, so another app can use it. modulo deletes the DNS record it made in your Cloudflare account."
            : "The app stops answering on this name and it is released, so another app can use it. Remove its DNS records at your provider too."
        }
        footer={
          <>
            <Btn onClick={() => setRemoving(null)}>Cancel</Btn>
            <Btn
              kind="danger"
              icon={<IconTrash {...ico} />}
              loading={remove.isPending}
              onClick={() => removing && remove.mutate(removing.id)}
            >
              Remove
            </Btn>
          </>
        }
      >
        {remove.error && <Banner tone="bad">{errorMessage(remove.error)}</Banner>}
      </Modal>
    </>
  );
}
