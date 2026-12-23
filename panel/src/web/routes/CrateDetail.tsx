import {
  IconAlertTriangle,
  IconKey,
  IconLink,
  IconRefresh,
  IconTrash,
  IconUnlink,
} from "@tabler/icons-react";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { useNavigate, useParams } from "@tanstack/react-router";
import { Tabs } from "radix-ui";
import { type ReactNode, useState } from "react";
import "../styles/db-browser.css";
import { CodeBlock } from "../components/CodeBlock";
import { type CratePerms, CratePill } from "../components/CrateCard";
import {
  type AppRef,
  crateErrorMessage,
  DeleteCrateDialog,
  LinkDialog,
  QuotaDialog,
  RotateDialog,
  UnlinkDialog,
} from "../components/CrateDialogs";
import { FilesTab } from "../components/CrateFiles";
import { Meter } from "../components/DatabaseCard";
import { Gated } from "../components/Gated";
import { useToast } from "../components/Toast";
import {
  Backlink,
  Banner,
  Btn,
  Empty,
  ErrorBanner,
  ico,
  PageHeader,
  Skeleton,
  Table,
  Tag,
  Time,
} from "../components/ui";
import { useProjectAccess } from "../lib/access";
import { api, unwrap } from "../lib/api";
import { managedKeys } from "../lib/changes";
import { formatMb, formatSize, sdkSnippet, usagePct } from "../lib/crates";
import { appsQuery, type CrateRow, crateQuery } from "../lib/queries";
import { useTitle } from "../lib/title";
import { cratePerms } from "./Crates";

export function NoBackupNotice() {
  return (
    <Banner tone="run" icon={<IconAlertTriangle {...ico} />}>
      <b>No backup, single disk.</b> This crate's files live on one disk with no copy. If the disk
      fails they are lost.
    </Banner>
  );
}

// "Use it from code": the names of the variables, the values that are not secret, and an SDK
// snippet that reads them. The access key and secret exist only inside the app after a deploy.
export function UseFromCode({ crate }: { crate: CrateRow }) {
  const prefix = crate.links[0]?.envPrefix ?? crate.connect.defaultPrefix;
  const names = crate.links[0]?.envNames ?? [];
  const shown: [string, string][] = [
    [`${prefix}ENDPOINT`, crate.connect.endpoint],
    [`${prefix}REGION`, crate.connect.region],
    [`${prefix}BUCKET`, crate.connect.bucket ?? "(set when the crate is ready)"],
    [`${prefix}FORCE_PATH_STYLE`, "true"],
  ];
  return (
    <section className="card card-b stack" style={{ gap: 12 }} aria-labelledby="cr-code">
      <h2 id="cr-code" style={{ margin: 0, fontSize: 15 }}>
        Use it from code
      </h2>
      <p className="muted sm" style={{ margin: 0 }}>
        Link the crate to an app and these variables appear in it at the next deploy. The access key
        and secret are made for that link, are never shown here, and open this crate only.
      </p>
      <dl className="kv">
        {shown.map(([k, v]) => (
          <div key={k} style={{ display: "contents" }}>
            <dt className="mono">{k}</dt>
            <dd className="mono">{v}</dd>
          </div>
        ))}
        {[`${prefix}ACCESS_KEY_ID`, `${prefix}SECRET_ACCESS_KEY`].map((k) => (
          <div key={k} style={{ display: "contents" }}>
            <dt className="mono">{k}</dt>
            <dd className="muted">Set at deploy. Write-only.</dd>
          </div>
        ))}
      </dl>
      {names.length > 0 && <span className="sr-only">Variables: {names.join(", ")}</span>}
      <CodeBlock code={sdkSnippet(prefix)} label="the S3 client example" />
    </section>
  );
}

export function LinksTab({
  slug,
  crate,
  perms,
  managedApps,
  onLink,
  onUnlink,
  onRotate,
  onRedeploy,
  redeploying,
}: {
  slug: string;
  crate: CrateRow;
  perms: CratePerms;
  managedApps: ReadonlySet<string>;
  onLink: () => void;
  onUnlink: (app: string) => void;
  onRotate: (app: string) => void;
  onRedeploy: () => void;
  redeploying?: boolean;
}) {
  void slug;
  const ready = crate.status === "ready";
  const stale = crate.links.filter((l) => l.needsRedeploy);
  return (
    <div className="cr-section">
      <div className="row wrap">
        <h2 style={{ margin: 0, fontSize: 15 }}>Linked apps</h2>
        <span className="sp" />
        <Gated allowed={perms.link} needs={perms.needs("crate.link")}>
          <Btn
            size="sm"
            icon={<IconLink {...ico} />}
            disabled={!perms.link || !ready}
            onClick={onLink}
          >
            Link app
          </Btn>
        </Gated>
      </div>
      {stale.length > 0 && ready && (
        <Banner
          tone="info"
          acts={
            perms.redeploy && (
              <Btn kind="primary" size="sm" loading={redeploying} onClick={onRedeploy}>
                Redeploy linked apps
              </Btn>
            )
          }
        >
          {stale.length} linked {stale.length === 1 ? "app needs" : "apps need"} a redeploy to use
          the current variables.
        </Banner>
      )}
      {crate.links.length === 0 ? (
        <Empty icon={<IconLink {...ico} className="ico lg" />} title="Not linked to any app">
          Link an app and it gets the S3 variables at its next deploy.
        </Empty>
      ) : (
        <Table
          label="Linked apps"
          stack
          cols={["App", "Variables", "Status", { h: "Key", cls: "hide-m" }, { h: "", cls: "r" }]}
        >
          {crate.links.map((l) => (
            <tr key={`${l.app}/${l.envPrefix}`}>
              <td>
                <b>{l.app}</b>
                {managedApps.has(l.app) && (
                  <>
                    {" "}
                    <Tag>Managed by modulo.yml</Tag>
                  </>
                )}
              </td>
              <td className="mono">{l.envPrefix}*</td>
              <td>
                <span className="row wrap" style={{ gap: 6 }}>
                  <span>{LINK_TEXT[l.status] ?? l.status}</span>
                  {l.needsRedeploy && <Tag>needs redeploy</Tag>}
                  {l.rotating && <Tag>rotating</Tag>}
                </span>
              </td>
              <td className="hide-m muted sm">
                {l.rotatedAt ? (
                  <>
                    rotated <Time iso={l.rotatedAt} />
                  </>
                ) : (
                  "original"
                )}
              </td>
              <td className="r">
                <span className="row" style={{ justifyContent: "flex-end", gap: 4 }}>
                  {perms.rotate && (
                    <Btn
                      size="sm"
                      kind="ghost"
                      icon={<IconKey {...ico} />}
                      disabled={l.status !== "ready"}
                      aria-label={`Rotate the key of ${l.app}`}
                      onClick={() => onRotate(l.app)}
                    >
                      Rotate
                    </Btn>
                  )}
                  <Gated allowed={perms.link} needs={perms.needs("crate.link")}>
                    <Btn
                      size="sm"
                      kind="ghost"
                      icon={<IconUnlink {...ico} />}
                      disabled={
                        !perms.link ||
                        (managedApps.has(l.app) && !perms.rotate) ||
                        l.status === "revoking"
                      }
                      aria-label={`Unlink ${l.app}`}
                      onClick={() => onUnlink(l.app)}
                    >
                      Unlink
                    </Btn>
                  </Gated>
                </span>
              </td>
            </tr>
          ))}
        </Table>
      )}
      <UseFromCode crate={crate} />
    </div>
  );
}

const LINK_TEXT: Record<string, string> = {
  pending: "linking",
  ready: "linked",
  revoking: "unlinking",
  failed: "failed",
};

export function SettingsTab({
  crate,
  perms,
  onQuota,
  onRetry,
  retrying,
  onDelete,
}: {
  crate: CrateRow;
  perms: CratePerms;
  onQuota: () => void;
  onRetry: () => void;
  retrying?: boolean;
  onDelete: () => void;
}) {
  const pct = usagePct(crate.bytesUsed, crate.quotaMb);
  return (
    <div className="cr-section">
      <section className="card card-b stack" style={{ gap: 12 }}>
        <h2 style={{ margin: 0, fontSize: 15 }}>Quota</h2>
        {pct !== null ? (
          <Meter
            pct={pct}
            label={`${formatSize(crate.bytesUsed ?? 0)} of ${formatMb(crate.quotaMb)}`}
          />
        ) : (
          <span className="muted sm">Size not measured yet. Quota {formatMb(crate.quotaMb)}.</span>
        )}
        <p className="muted sm" style={{ margin: 0 }}>
          The quota is approximate. Garage checks it when a write starts, so a burst of writes can
          run a little over, and the size shown is refreshed every few minutes.
        </p>
        <div className="row">
          <Gated allowed={perms.quota} needs={perms.needs("crate.quota")}>
            <Btn size="sm" disabled={!perms.quota || crate.status !== "ready"} onClick={onQuota}>
              Change quota
            </Btn>
          </Gated>
        </div>
      </section>
      <NoBackupNotice />
      {crate.status === "error" && (
        <Banner
          tone="bad"
          acts={
            perms.add && (
              <Btn size="sm" icon={<IconRefresh {...ico} />} loading={retrying} onClick={onRetry}>
                Retry
              </Btn>
            )
          }
        >
          <b>Couldn't be set up.</b> {crate.error ?? "Retry once. If it fails again, ask an admin."}
        </Banner>
      )}
      <section className="card card-b stack" style={{ gap: 8 }}>
        <h2 style={{ margin: 0, fontSize: 15 }}>About</h2>
        <dl className="kv">
          <dt>Created</dt>
          <dd>
            <Time iso={crate.createdAt} />
          </dd>
          <dt>Created by</dt>
          <dd>
            {crate.createdVia === "modulo_yml"
              ? `modulo.yml${crate.sourceApp ? ` (${crate.sourceApp})` : ""}`
              : "the panel"}
          </dd>
          <dt>Files</dt>
          <dd>{crate.objectsUsed ?? "not counted yet"}</dd>
        </dl>
      </section>
      <section className="card card-b stack" style={{ gap: 8 }}>
        <h2 style={{ margin: 0, fontSize: 15 }}>Delete this crate</h2>
        <p className="muted sm" style={{ margin: 0 }}>
          Erases every file and revokes every key. Apps linked to it lose access at once.
        </p>
        <div className="row">
          <Gated allowed={perms.del} needs={perms.needs("crate.delete")}>
            <Btn
              kind="danger"
              size="sm"
              icon={<IconTrash {...ico} />}
              disabled={!perms.del || crate.status === "deleting"}
              onClick={onDelete}
            >
              Delete crate
            </Btn>
          </Gated>
        </div>
      </section>
    </div>
  );
}

type Dlg =
  | { kind: "link" }
  | { kind: "unlink"; app: string }
  | { kind: "rotate"; app: string }
  | { kind: "quota" }
  | { kind: "delete" }
  | null;

export function CrateDetail() {
  const { slug, crate: name } = useParams({ strict: false }) as { slug: string; crate: string };
  useTitle(name);
  const access = useProjectAccess(slug);
  const q = useQuery(crateQuery(slug, name));
  const apps = useQuery(appsQuery(slug));
  const qc = useQueryClient();
  const toast = useToast();
  const navigate = useNavigate();
  const [dlg, setDlg] = useState<Dlg>(null);
  const [tab, setTab] = useState("files");
  const perms = cratePerms(access);
  const path = { slug, crate: name };

  const refresh = () => qc.invalidateQueries({ queryKey: ["project", slug, "crates"] });
  const done = (msg: string, after?: () => void) => async () => {
    toast(msg);
    setDlg(null);
    after?.();
    await refresh();
  };

  const link = useMutation({
    mutationFn: (v: { app: string; envPrefix?: string }) =>
      unwrap(
        api.projects[":slug"].crates[":crate"].links[":app"].$put({
          param: { ...path, app: v.app },
          json: v.envPrefix ? { envPrefix: v.envPrefix } : {},
        }),
      ),
    onSuccess: (_o, v) => done(`Linking ${v.app}. Redeploy it to apply.`)(),
  });
  const unlink = useMutation({
    mutationFn: (app: string) =>
      unwrap(
        api.projects[":slug"].crates[":crate"].links[":app"].$delete({ param: { ...path, app } }),
      ),
    onSuccess: (_o, app) => done(`Unlinking ${app}`)(),
  });
  const rotate = useMutation({
    mutationFn: (app: string) =>
      unwrap(
        api.projects[":slug"].crates[":crate"].links[":app"].rotate.$post({
          param: { ...path, app },
        }),
      ),
    onSuccess: (_o, app) => done(`Rotating the key of ${app}. Redeploy it to apply.`)(),
  });
  const quota = useMutation({
    mutationFn: (quotaMb: number) =>
      unwrap(
        api.projects[":slug"].crates[":crate"].quota.$patch({ param: path, json: { quotaMb } }),
      ),
    onSuccess: () => done("Quota saved")(),
  });
  const retry = useMutation({
    mutationFn: () => unwrap(api.projects[":slug"].crates[":crate"].retry.$post({ param: path })),
    onSuccess: () => done(`Retrying ${name}`)(),
  });
  const del = useMutation({
    mutationFn: (confirm: string) =>
      unwrap(api.projects[":slug"].crates[":crate"].$delete({ param: path, json: { confirm } })),
    onSuccess: async () => {
      toast(`Deleting ${name}`);
      setDlg(null);
      await refresh();
      void navigate({ to: "/projects/$slug/crates", params: { slug } });
    },
  });
  const redeploy = useMutation({
    mutationFn: () =>
      unwrap(api.projects[":slug"].crates[":crate"]["redeploy-linked"].$post({ param: path })),
    onSuccess: async (o) => {
      if (o.requested.length > 0 && o.queued.length === 0) {
        toast("Waiting for approval");
        await qc.invalidateQueries({ queryKey: ["project", slug, "changes"] });
        return;
      }
      toast(`Redeploy queued for the apps linked to ${name}`);
      await Promise.all([refresh(), qc.invalidateQueries({ queryKey: ["project", slug, "apps"] })]);
    },
  });

  if (q.isError) {
    return (
      <>
        <Backlink to={`/projects/${slug}/crates`}>Crates</Backlink>
        <ErrorBanner error={q.error} retry={() => void q.refetch()} />
      </>
    );
  }
  if (q.isPending) {
    return (
      <>
        <Skeleton w="30%" h={28} />
        <Skeleton w="100%" h={160} mt={16} />
      </>
    );
  }
  const crate = q.data;
  const managedApps = new Set(
    (apps.data?.apps ?? []).filter((a) => managedKeys(a).crates).map((a) => a.slug),
  );
  const appRefs: AppRef[] = (apps.data?.apps ?? []).map((a) => ({
    slug: a.slug,
    name: a.name,
    managed: managedApps.has(a.slug),
  }));
  const asRow = crate as unknown as CrateRow;

  const tabs: [string, string, ReactNode][] = [
    ["files", "Files", <FilesTab key="f" slug={slug} crate={asRow} perms={perms} />],
    [
      "links",
      "Links",
      <LinksTab
        key="l"
        slug={slug}
        crate={asRow}
        perms={perms}
        managedApps={managedApps}
        onLink={() => {
          link.reset();
          setDlg({ kind: "link" });
        }}
        onUnlink={(app) => {
          unlink.reset();
          setDlg({ kind: "unlink", app });
        }}
        onRotate={(app) => {
          rotate.reset();
          setDlg({ kind: "rotate", app });
        }}
        onRedeploy={() => redeploy.mutate()}
        redeploying={redeploy.isPending}
      />,
    ],
    [
      "settings",
      "Settings",
      <SettingsTab
        key="s"
        crate={asRow}
        perms={perms}
        onQuota={() => {
          quota.reset();
          setDlg({ kind: "quota" });
        }}
        onRetry={() => retry.mutate()}
        retrying={retry.isPending}
        onDelete={() => {
          del.reset();
          setDlg({ kind: "delete" });
        }}
      />,
    ],
  ];

  return (
    <div className="db-page">
      <Backlink to={`/projects/${slug}/crates`}>Crates</Backlink>
      <PageHeader
        label={`${access.project?.name ?? slug} · crate`}
        title={crate.name}
        sub={
          <span className="row" style={{ gap: 8 }}>
            <CratePill status={crate.status} />
            <span>{formatMb(crate.quotaMb)} quota · private to this project</span>
          </span>
        }
      />
      {redeploy.error && <Banner tone="bad">{crateErrorMessage(redeploy.error)}</Banner>}
      <Tabs.Root value={tab} onValueChange={setTab}>
        <Tabs.List className="cr-tabs" aria-label="Crate sections">
          {tabs.map(([id, label]) => (
            <Tabs.Trigger key={id} value={id}>
              {label}
            </Tabs.Trigger>
          ))}
        </Tabs.List>
        {tabs.map(([id, , body]) => (
          <Tabs.Content key={id} value={id}>
            {body}
          </Tabs.Content>
        ))}
      </Tabs.Root>
      <LinkDialog
        key={`link-${dlg?.kind === "link" ? "open" : "closed"}`}
        crate={dlg?.kind === "link" ? asRow : null}
        apps={appRefs}
        onClose={() => setDlg(null)}
        pending={link.isPending}
        error={link.error}
        onSubmit={(v) => link.mutate(v)}
      />
      <UnlinkDialog
        target={dlg?.kind === "unlink" ? { crate: name, app: dlg.app } : null}
        onClose={() => setDlg(null)}
        pending={unlink.isPending}
        error={unlink.error}
        onConfirm={() => dlg?.kind === "unlink" && unlink.mutate(dlg.app)}
      />
      <RotateDialog
        target={dlg?.kind === "rotate" ? { crate: name, app: dlg.app } : null}
        onClose={() => setDlg(null)}
        pending={rotate.isPending}
        error={rotate.error}
        onConfirm={() => dlg?.kind === "rotate" && rotate.mutate(dlg.app)}
      />
      <QuotaDialog
        key={`quota-${dlg?.kind === "quota" ? "open" : "closed"}`}
        crate={dlg?.kind === "quota" ? asRow : null}
        onClose={() => setDlg(null)}
        pending={quota.isPending}
        error={quota.error}
        onSubmit={(mb) => quota.mutate(mb)}
      />
      <DeleteCrateDialog
        key={`del-${dlg?.kind === "delete" ? "open" : "closed"}`}
        crate={dlg?.kind === "delete" ? asRow : null}
        onClose={() => setDlg(null)}
        pending={del.isPending}
        error={del.error}
        onConfirm={(c) => del.mutate(c)}
      />
    </div>
  );
}
