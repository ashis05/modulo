import { IconAlertTriangle, IconBucket, IconPlus } from "@tabler/icons-react";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { type ReactNode, useState } from "react";
import "../styles/db-browser.css";
import { CrateCard, type CratePerms } from "../components/CrateCard";
import { AddCrateDialog } from "../components/CrateDialogs";
import { Gated } from "../components/Gated";
import { useToast } from "../components/Toast";
import { Banner, Btn, Empty, ErrorBanner, ico, PageHeader, Rise, Skeleton } from "../components/ui";
import { useProjectAccess } from "../lib/access";
import { api, unwrap } from "../lib/api";
import { formatMb } from "../lib/crates";
import { type CratesData, crateOptionsQuery, cratesQuery } from "../lib/queries";
import { useTitle } from "../lib/title";

export function NoBackupNote() {
  return (
    <Banner tone="run" icon={<IconAlertTriangle {...ico} />}>
      <b>Crates have no backup.</b> Files live on one disk with no copy, so a disk failure loses
      them. Keep anything you can't recreate somewhere else too.
    </Banner>
  );
}

// Everything the screen shows, with no fetching and no dialogs, so each state can be rendered
// on its own.
export function CratesView({
  slug,
  data,
  loading,
  error,
  retry,
  perms,
  onAdd,
}: {
  slug: string;
  data: CratesData | undefined;
  loading: boolean;
  error: unknown;
  retry?: () => void;
  perms: CratePerms;
  onAdd: () => void;
}): ReactNode {
  return (
    <>
      <NoBackupNote />
      {error ? (
        <ErrorBanner error={error} retry={retry} />
      ) : loading || !data ? (
        <div className="card card-b" aria-busy="true">
          <Skeleton w="30%" h={16} />
          <Skeleton w="60%" h={12} mt={14} />
          <Skeleton w="45%" h={12} mt={10} />
        </div>
      ) : data.crates.length === 0 ? (
        <Empty
          icon={<IconBucket {...ico} className="ico lg" />}
          title="No crates"
          action={
            perms.add ? (
              <Btn kind="primary" icon={<IconPlus {...ico} />} onClick={onAdd}>
                Add crate
              </Btn>
            ) : undefined
          }
        >
          A crate is private file storage for this project, reached over S3. Link it to an app and
          the app gets its settings at the next deploy.
        </Empty>
      ) : (
        <>
          <div className="cr-grid">
            {data.crates.map((c, i) => (
              <Rise key={c.id} i={i + 2}>
                <CrateCard slug={slug} crate={c} perms={perms} />
              </Rise>
            ))}
          </div>
          <p className="muted sm dbc-note">
            {data.budget.used} of {data.budget.limit} crates used in this project. The server shares{" "}
            {formatMb(data.budget.platform.quotaMbLimit)} of crate quota between all projects.
          </p>
        </>
      )}
    </>
  );
}

export function cratePerms(access: ReturnType<typeof useProjectAccess>): CratePerms {
  return {
    view: access.can("crate.view"),
    browse: access.can("crate.browse"),
    upload: access.can("crate.upload"),
    delObject: access.can("crate.delete_object"),
    add: access.can("crate.add"),
    link: access.can("crate.link"),
    rotate: access.can("crate.rotate"),
    quota: access.can("crate.quota"),
    del: access.can("crate.delete"),
    redeploy: access.can("crate.link") && access.can("deploy.trigger"),
    needs: access.needs,
  };
}

export function Crates({ slug }: { slug: string }) {
  useTitle("Crates");
  const access = useProjectAccess(slug);
  const qc = useQueryClient();
  const toast = useToast();
  const list = useQuery(cratesQuery(slug));
  const options = useQuery(crateOptionsQuery(slug));
  const [adding, setAdding] = useState(false);
  const perms = cratePerms(access);

  const add = useMutation({
    mutationFn: (v: { name: string; quotaMb: number }) =>
      unwrap(api.projects[":slug"].crates.$post({ param: { slug }, json: v })),
    onSuccess: async (_o, v) => {
      toast(`Creating ${v.name}. This takes a few seconds.`);
      setAdding(false);
      await qc.invalidateQueries({ queryKey: ["project", slug, "crates"] });
    },
  });

  return (
    <div className="db-page">
      <PageHeader
        label={`${access.project?.name ?? slug} · crates`}
        title="Crates"
        sub={
          <span>
            Private file storage for your apps, over S3. Declare them in code with{" "}
            <a className="link" href="/docs/modulo-yml">
              modulo.yml
            </a>
            , and see{" "}
            <a className="link" href="/docs/crates">
              how to use one
            </a>
            .
          </span>
        }
        acts={
          <Gated allowed={perms.add} needs={access.needs("crate.add")}>
            <Btn
              kind="primary"
              icon={<IconPlus {...ico} />}
              disabled={!perms.add}
              onClick={() => {
                add.reset();
                setAdding(true);
              }}
            >
              Add crate
            </Btn>
          </Gated>
        }
      />
      <CratesView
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
      />
      <AddCrateDialog
        key={adding ? "open" : "closed"}
        open={adding}
        onOpenChange={setAdding}
        existing={list.data?.crates ?? []}
        limit={options.data?.limits.perProject ?? 5}
        pending={add.isPending}
        error={add.error}
        onSubmit={(v) => add.mutate(v)}
      />
    </div>
  );
}
