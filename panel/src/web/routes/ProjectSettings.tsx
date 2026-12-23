import { IconLock, IconTrash } from "@tabler/icons-react";
import { useMutation, useQueryClient } from "@tanstack/react-query";
import { Link, useNavigate } from "@tanstack/react-router";
import { useEffect, useState } from "react";
import { Modal } from "../components/Dialog";
import { EnvTable } from "../components/EnvTable";
import { Gated } from "../components/Gated";
import { useToast } from "../components/Toast";
import { Banner, Btn, Field, ico, PageHeader, Rise, TextInput } from "../components/ui";
import { useProjectAccess } from "../lib/access";
import { api, unwrap } from "../lib/api";
import { ApiFailure, errorMessage } from "../lib/errors";
import { useTitle } from "../lib/title";
import { NoAccess } from "./Members";

const names = (v: unknown): string[] =>
  Array.isArray(v) ? v.filter((x): x is string => typeof x === "string") : [];

// The 409 from a delete that was refused: say what to remove first.
function BlockedDelete({ error }: { error: unknown }) {
  if (error instanceof ApiFailure && error.code === "has_apps_or_databases") {
    const apps = names(error.body.apps);
    const dbs = names(error.body.databases);
    return (
      <>
        <b>Remove these first.</b> A project can only be deleted when it has no apps and no
        databases.
        {apps.length > 0 && (
          <div className="sm">
            Apps: <span className="mono">{apps.join(", ")}</span>
          </div>
        )}
        {dbs.length > 0 && (
          <div className="sm">
            Databases: <span className="mono">{dbs.join(", ")}</span>
          </div>
        )}
      </>
    );
  }
  return <>{errorMessage(error)}</>;
}

export function ProjectSettings({ slug }: { slug: string }) {
  useTitle("Settings");
  const access = useProjectAccess(slug);
  const qc = useQueryClient();
  const toast = useToast();
  const navigate = useNavigate();
  const [name, setName] = useState("");
  const [confirmOpen, setConfirmOpen] = useState(false);
  const [typed, setTyped] = useState("");

  const current = access.project?.name;
  useEffect(() => {
    if (current !== undefined) setName(current);
  }, [current]);

  const rename = useMutation({
    mutationFn: () =>
      unwrap(api.projects[":slug"].$patch({ param: { slug }, json: { name: name.trim() } })),
    onSuccess: async () => {
      toast("Project saved");
      await Promise.all([
        qc.invalidateQueries({ queryKey: ["project", slug] }),
        qc.invalidateQueries({ queryKey: ["projects"] }),
      ]);
    },
  });

  const del = useMutation({
    mutationFn: () =>
      unwrap(api.projects[":slug"].$delete({ param: { slug }, json: { confirm: typed } })),
    onSuccess: async () => {
      setConfirmOpen(false);
      qc.removeQueries({ queryKey: ["project", slug] });
      await qc.invalidateQueries({ queryKey: ["projects"] });
      toast(`Project ${current ?? slug} deleted`);
      await navigate({ to: "/projects" });
    },
  });

  if (access.loading) return <PageHeader title="Settings" sub={slug} />;
  // Env vars are open to anyone who can see the project (the API gates the
  // writes); renaming and deleting still need their own roles.
  const canRename = access.can("project.rename");
  if (!canRename && !access.can("project.view")) {
    return <NoAccess needs={access.needs("project.rename")} />;
  }

  const canDelete = access.can("project.delete");
  const dirty = name.trim() !== "" && name.trim() !== current;

  return (
    <div className="pg">
      <PageHeader label={slug} title="Settings" sub="Source, environment and ownership." />
      {canRename && (
        <Rise i={1}>
          <form
            className="pg-setsec"
            onSubmit={(e) => {
              e.preventDefault();
              if (dirty) rename.mutate();
            }}
          >
            <div>
              <h2>General</h2>
              <p className="desc">
                The project groups apps, databases and members. Its slug can't be changed.
              </p>
            </div>
            <div>
              <div className="stack" style={{ gap: 16 }}>
                <Field label="Project name">
                  <TextInput
                    value={name}
                    maxLength={80}
                    onChange={(e) => {
                      setName(e.target.value);
                      rename.reset();
                    }}
                  />
                </Field>
                <Field label="Slug" hint="Slugs can't be changed.">
                  <div className="input mono" style={{ color: "var(--muted)" }}>
                    {slug}
                    <span className="sp" />
                    <IconLock {...ico} aria-hidden="true" />
                  </div>
                </Field>
                {rename.error && (
                  <p className="sm" role="alert" style={{ color: "var(--bad)" }}>
                    {errorMessage(rename.error)}
                  </p>
                )}
              </div>
              <div className="sf">
                <Btn type="submit" kind="primary" loading={rename.isPending} disabled={!dirty}>
                  Save
                </Btn>
              </div>
            </div>
          </form>
        </Rise>
      )}
      <Rise i={2}>
        <section className="pg-setsec pg-wide">
          <div>
            <h2>Shared variables</h2>
            <p className="desc">
              Applied to every app in this project. An app's own variable with the same name
              overrides it.
            </p>
          </div>
          <div>
            <EnvTable slug={slug} />
          </div>
        </section>
      </Rise>
      {access.can("backup.view") && (
        <Rise i={3}>
          <section className="pg-setsec">
            <div>
              <h2>Backups</h2>
              <p className="desc">
                Back up this project's databases to your own bucket, encrypted to a key only you
                hold.
              </p>
            </div>
            <div className="pg-dz">
              <span className="pg-sm">
                Schedule, bucket, key and restore live on their own page.
              </span>
              <Link to="/projects/$slug/backups" params={{ slug }} className="btn">
                Open backups
              </Link>
            </div>
          </section>
        </Rise>
      )}
      {canRename && (
        <Rise i={4}>
          <section className="pg-setsec danger">
            <div>
              <h2>Danger zone</h2>
              <p className="desc">This needs the owner role and can't be undone from the panel.</p>
            </div>
            <div className="pg-dz">
              <div>
                <b>Delete project</b>
                <span className="pg-sm">
                  Removes the project, its members and its pending invites. A project with apps or
                  databases must be emptied first.
                </span>
              </div>
              <Gated allowed={canDelete} needs={access.needs("project.delete")}>
                <Btn
                  kind="danger"
                  icon={<IconTrash {...ico} />}
                  disabled={!canDelete}
                  onClick={() => {
                    setTyped("");
                    del.reset();
                    setConfirmOpen(true);
                  }}
                >
                  Delete {current ?? slug}
                </Btn>
              </Gated>
            </div>
          </section>
        </Rise>
      )}

      <Modal
        open={confirmOpen}
        onOpenChange={setConfirmOpen}
        title={`Delete ${current ?? slug}?`}
        description="This removes the project, its members and its pending invites. It can't be undone."
        footer={
          <>
            <Btn onClick={() => setConfirmOpen(false)}>Cancel</Btn>
            <Btn
              kind="danger"
              icon={<IconTrash {...ico} />}
              loading={del.isPending}
              disabled={typed !== slug}
              onClick={() => del.mutate()}
            >
              Delete project
            </Btn>
          </>
        }
      >
        <Field label={`Type ${slug} to confirm`}>
          <TextInput
            mono
            value={typed}
            autoComplete="off"
            onChange={(e) => setTyped(e.target.value)}
          />
        </Field>
        {del.error && (
          <div style={{ marginTop: 12 }}>
            <Banner tone="bad">
              <BlockedDelete error={del.error} />
            </Banner>
          </div>
        )}
      </Modal>
    </div>
  );
}
