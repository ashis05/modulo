import { IconAlertTriangle, IconDatabase, IconPlus } from "@tabler/icons-react";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { type ReactNode, useState } from "react";
import { DatabaseCard, type DbPerms } from "../components/DatabaseCard";
import {
  AddDatabaseDialog,
  type AppRef,
  DeleteDatabaseDialog,
  dbErrorMessage,
  LinkAppsDialog,
  type LinkChoice,
  RestartDialog,
  RotateDialog,
} from "../components/DatabaseDialogs";
import { Gated } from "../components/Gated";
import { useToast } from "../components/Toast";
import { Banner, Btn, Empty, ErrorBanner, ico, PageHeader, Rise, Skeleton } from "../components/ui";
import { useProjectAccess } from "../lib/access";
import { api, unwrap } from "../lib/api";
import { managedKeys } from "../lib/changes";
import {
  appsQuery,
  type DatabaseOptions,
  type DatabaseRow,
  type DatabasesData,
  databaseOptionsQuery,
  databasesQuery,
} from "../lib/queries";
import { useTitle } from "../lib/title";

export function NoBackupBanner() {
  return (
    <Banner tone="run" icon={<IconAlertTriangle {...ico} />}>
      <b>Backups are per project.</b> Set up a backup target and schedule under the project's
      Backups page. Until then, a disk failure loses this data.
    </Banner>
  );
}

// Everything the screen shows, with no fetching and no dialogs, so each state
// can be rendered on its own.
export function DatabasesView({
  slug,
  data,
  loading,
  error,
  retry,
  perms,
  onAdd,
  dbProps,
}: {
  slug: string;
  data: DatabasesData | undefined;
  loading: boolean;
  error: unknown;
  retry?: () => void;
  perms: DbPerms;
  onAdd: () => void;
  dbProps: (d: DatabaseRow) => {
    onLink: () => void;
    onRestart: () => void;
    onRotate: () => void;
    onDelete: () => void;
    onRetry: () => void;
    retrying?: boolean;
    onRedeploy: () => void;
    redeploying?: boolean;
    managedApps?: ReadonlySet<string>;
  };
}): ReactNode {
  return (
    <>
      <NoBackupBanner />
      {error ? (
        <ErrorBanner error={error} retry={retry} />
      ) : loading || !data ? (
        <div className="card card-b" aria-busy="true">
          <Skeleton w="30%" h={16} />
          <Skeleton w="60%" h={12} mt={14} />
          <Skeleton w="45%" h={12} mt={10} />
        </div>
      ) : data.databases.length === 0 ? (
        <Empty
          icon={<IconDatabase {...ico} className="ico lg" />}
          title="No databases"
          action={
            perms.add ? (
              <Btn kind="primary" icon={<IconPlus {...ico} />} onClick={onAdd}>
                Add database
              </Btn>
            ) : undefined
          }
        >
          Add Postgres or Redis on this project's private network. The connection URL is added to
          your apps automatically.
        </Empty>
      ) : (
        <>
          <div className="dbc-grid">
            {data.databases.map((d, i) => (
              <Rise key={d.id} i={i + 2}>
                <DatabaseCard slug={slug} db={d} perms={perms} {...dbProps(d)} />
              </Rise>
            ))}
          </div>
          <p className="muted sm dbc-note">
            Databases are only reachable from apps in this project. They have no public port. Open a
            database to browse it here.
          </p>
          <p className="muted sm">
            An app can connect only to its own database, so turn off any "create the database if
            missing" step in the app.
          </p>
        </>
      )}
    </>
  );
}

export function Databases({ slug }: { slug: string }) {
  useTitle("Databases");
  const access = useProjectAccess(slug);
  const qc = useQueryClient();
  const toast = useToast();
  const list = useQuery(databasesQuery(slug));
  const apps = useQuery(appsQuery(slug));
  const options = useQuery(databaseOptionsQuery(slug));

  const [adding, setAdding] = useState(false);
  const [linking, setLinking] = useState<DatabaseRow | null>(null);
  const [restarting, setRestarting] = useState<DatabaseRow | null>(null);
  const [rotating, setRotating] = useState<DatabaseRow | null>(null);
  const [deleting, setDeleting] = useState<DatabaseRow | null>(null);

  const perms: DbPerms = {
    read: access.can("database.read"),
    add: access.can("database.add"),
    link: access.can("database.link"),
    restart: access.can("database.restart"),
    rotate: access.can("database.rotate"),
    del: access.can("database.delete"),
    skipFinal: access.can("backup.manage"),
    redeploy: access.can("database.link") && access.can("deploy.trigger"),
    approve: access.can("deploy.approve"),
    needs: access.needs,
  };

  const refresh = () => qc.invalidateQueries({ queryKey: ["project", slug, "databases"] });
  const path = (db: string) => ({ slug, db });

  const add = useMutation({
    mutationFn: (v: { name: string; kind: string; version: string; links: LinkChoice[] }) =>
      unwrap(
        api.projects[":slug"].databases.$post({
          param: { slug },
          json: {
            name: v.name,
            kind: v.kind as "postgres" | "redis",
            version: v.version,
            links: v.links.length ? v.links : undefined,
          },
        }),
      ),
    onSuccess: async (_o, v) => {
      toast(`Creating ${v.name}. This takes about 10 seconds.`);
      setAdding(false);
      await refresh();
    },
  });
  const retry = useMutation({
    mutationFn: (db: string) =>
      unwrap(api.projects[":slug"].databases[":db"].retry.$post({ param: path(db) })),
    onSuccess: async (_o, db) => {
      toast(`Retrying ${db}`);
      await refresh();
    },
  });
  const restart = useMutation({
    mutationFn: (db: string) =>
      unwrap(api.projects[":slug"].databases[":db"].restart.$post({ param: path(db) })),
    onSuccess: async (_o, db) => {
      toast(`Restarting ${db}`);
      setRestarting(null);
      await refresh();
    },
  });
  const rotate = useMutation({
    mutationFn: (db: string) =>
      unwrap(api.projects[":slug"].databases[":db"]["rotate-password"].$post({ param: path(db) })),
    onSuccess: async (_o, db) => {
      toast(`Rotating the password of ${db}`);
      setRotating(null);
      await Promise.all([refresh(), qc.invalidateQueries({ queryKey: ["project", slug, "apps"] })]);
    },
  });
  const del = useMutation({
    mutationFn: (v: { db: string; confirm: string; skip?: string }) =>
      unwrap(
        api.projects[":slug"].databases[":db"].$delete({
          param: path(v.db),
          json: v.skip
            ? { confirm: v.confirm, finalBackup: "skip" as const, confirmSkip: v.skip }
            : { confirm: v.confirm },
        }),
      ),
    onSuccess: async (o, v) => {
      toast(
        o.finalBackup === "required"
          ? `Taking a final backup of ${v.db}, then deleting it`
          : `Deleting ${v.db}`,
      );
      setDeleting(null);
      await refresh();
    },
  });
  const links = useMutation({
    mutationFn: async (v: { db: string; put: LinkChoice[]; remove: string[] }) => {
      for (const l of v.put) {
        await unwrap(
          api.projects[":slug"].databases[":db"].links[":app"].$put({
            param: { ...path(v.db), app: l.app },
            json: l.envKey ? { envKey: l.envKey } : {},
          }),
        );
      }
      for (const app of v.remove) {
        await unwrap(
          api.projects[":slug"].databases[":db"].links[":app"].$delete({
            param: { ...path(v.db), app },
          }),
        );
      }
    },
    // A partial save still changed rows: show what is there now.
    onSettled: () => refresh(),
    onSuccess: () => {
      toast("Links saved. Redeploy to apply.");
      setLinking(null);
    },
  });
  const redeploy = useMutation({
    mutationFn: (db: string) =>
      unwrap(api.projects[":slug"].databases[":db"]["redeploy-linked"].$post({ param: path(db) })),
    onSuccess: async (o, db) => {
      // Without deploy.approve the API only files a request for each app.
      if (o.requested.length > 0 && o.queued.length === 0) {
        toast("Waiting for approval");
        await qc.invalidateQueries({ queryKey: ["project", slug, "changes"] });
        return;
      }
      toast(`Redeploy queued for the apps linked to ${db}`);
      await Promise.all([refresh(), qc.invalidateQueries({ queryKey: ["project", slug, "apps"] })]);
    },
  });

  const managedApps = new Set(
    (apps.data?.apps ?? []).filter((a) => managedKeys(a).databases).map((a) => a.slug),
  );
  const appRefs: AppRef[] = (apps.data?.apps ?? []).map((a) => ({
    slug: a.slug,
    name: a.name,
    managed: managedApps.has(a.slug),
  }));
  const all = list.data?.databases ?? [];
  const versions = (options.data as DatabaseOptions | undefined)?.versions;

  return (
    <div className="db-page">
      <PageHeader
        label={`${access.project?.name ?? slug} · databases`}
        title="Databases"
        sub={
          <span>
            Each database lives on the project network. No port is published. Declare them in code
            with{" "}
            <a className="link" href="/docs/modulo-yml">
              modulo.yml
            </a>
            .
          </span>
        }
        acts={
          <Gated allowed={perms.add} needs={access.needs("database.add")}>
            <Btn
              kind="primary"
              icon={<IconPlus {...ico} />}
              disabled={!perms.add}
              onClick={() => {
                add.reset();
                setAdding(true);
              }}
            >
              Add database
            </Btn>
          </Gated>
        }
      />
      <DatabasesView
        slug={slug}
        data={list.data}
        loading={list.isPending}
        error={list.error}
        retry={() => void list.refetch()}
        perms={perms}
        onAdd={() => {
          add.reset();
          setAdding(true);
        }}
        dbProps={(d) => ({
          onLink: () => {
            links.reset();
            setLinking(d);
          },
          onRestart: () => {
            restart.reset();
            setRestarting(d);
          },
          onRotate: () => {
            rotate.reset();
            setRotating(d);
          },
          onDelete: () => {
            del.reset();
            setDeleting(d);
          },
          onRetry: () => retry.mutate(d.name),
          retrying: retry.isPending && retry.variables === d.name,
          onRedeploy: () => redeploy.mutate(d.name),
          redeploying: redeploy.isPending && redeploy.variables === d.name,
          managedApps,
        })}
      />
      {redeploy.error && <Banner tone="bad">{dbErrorMessage(redeploy.error)}</Banner>}
      <AddDatabaseDialog
        key={adding ? "open" : "closed"}
        open={adding}
        onOpenChange={setAdding}
        apps={appRefs}
        existing={all}
        versions={versions}
        pending={add.isPending}
        error={add.error}
        onSubmit={(v) => add.mutate(v)}
      />
      <LinkAppsDialog
        key={`link-${linking?.id ?? "none"}`}
        db={linking}
        onClose={() => setLinking(null)}
        apps={appRefs}
        all={all}
        pending={links.isPending}
        error={links.error}
        onSave={(c) => linking && links.mutate({ db: linking.name, ...c })}
      />
      <RestartDialog
        db={restarting}
        onClose={() => setRestarting(null)}
        pending={restart.isPending}
        error={restart.error}
        onConfirm={() => restarting && restart.mutate(restarting.name)}
      />
      <RotateDialog
        db={rotating}
        onClose={() => setRotating(null)}
        pending={rotate.isPending}
        error={rotate.error}
        onConfirm={() => rotating && rotate.mutate(rotating.name)}
      />
      <DeleteDatabaseDialog
        key={`del-${deleting?.id ?? "none"}`}
        db={deleting}
        onClose={() => setDeleting(null)}
        pending={del.isPending}
        error={del.error}
        canSkip={perms.skipFinal}
        onConfirm={(confirm, skip) => deleting && del.mutate({ db: deleting.name, confirm, skip })}
      />
    </div>
  );
}
