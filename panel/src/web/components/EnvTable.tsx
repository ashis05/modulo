import { IconClipboardText, IconLock, IconPlus, IconRocket, IconTrash } from "@tabler/icons-react";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { type ComponentProps, type ReactNode, useState } from "react";
import { useProjectAccess } from "../lib/access";
import { api, unwrap } from "../lib/api";
import { keyProblem, parseDotenv } from "../lib/dotenv";
import { errorMessage } from "../lib/errors";
import { envQuery, redeployApp } from "../lib/queries";
import { ApBan, ApEmpty, ApTable, ApTableSkeleton } from "./ApUi";
import { Modal } from "./Dialog";
import { Gated } from "./Gated";
import { HoldButton } from "./HoldButton";
import { SideSheet } from "./SideSheet";
import { useToast } from "./Toast";
import { Banner, Btn, ErrorBanner, Field, ico, PageHeader, TextInput, Time } from "./ui";

type Scope = "app" | "project";
export type EnvRow = {
  key: string;
  scope: Scope;
  updatedAt: string;
  updatedBy: string | null;
};

// A multi-line value box styled like the other inputs. The value is never
// shown back: every dialog opens with this empty.
function ValueBox(props: ComponentProps<"textarea">) {
  return <textarea {...props} className="ap-ta" autoComplete="off" spellCheck={false} />;
}

const COLS = ["Name", "Value", { h: "", cls: "r" }];

// The variable list. A row carries a name and when it was set, never a value: the API sends none,
// and this view only ever draws "•••••" (tests/app-pages-ui.test.ts feeds it a stray value to prove it).
export function EnvList({
  rows,
  canEdit,
  needs,
  onReplace,
  onDelete,
}: {
  rows: EnvRow[];
  canEdit: boolean;
  needs?: string;
  onReplace: (key: string) => void;
  onDelete: (key: string) => void;
}) {
  return (
    <ApTable cols={COLS} label="Environment variables">
      {rows.map((r) => (
        <tr key={r.key}>
          <td className="key">
            <span className="ap-mono">{r.key}</span>
          </td>
          <td>
            <span className="ap-mask">
              <IconLock {...ico} />
              •••••{" "}
              <span className="sm">
                set <Time iso={r.updatedAt} />
              </span>
            </span>
          </td>
          <td className="r">
            <div className="acts">
              {r.updatedBy && <span className="sm">@{r.updatedBy}</span>}
              <Gated allowed={canEdit} needs={needs}>
                <Btn
                  size="sm"
                  disabled={!canEdit}
                  aria-label={`Replace ${r.key}`}
                  onClick={() => onReplace(r.key)}
                >
                  Replace
                </Btn>
              </Gated>
              <Gated allowed={canEdit} needs={needs}>
                <Btn
                  kind="ghost"
                  size="sm"
                  icon={<IconTrash {...ico} />}
                  disabled={!canEdit}
                  aria-label={`Delete ${r.key}`}
                  onClick={() => onDelete(r.key)}
                />
              </Gated>
            </div>
          </td>
        </tr>
      ))}
    </ApTable>
  );
}

// The project's shared variables as an app sees them: names only, never a value. A name the app
// also sets is marked "overridden". Anything but the key and its scope on a row is ignored.
export function InheritedVars({
  rows,
  overridden,
}: {
  rows: Array<{ key: string }>;
  overridden: Set<string>;
}) {
  if (rows.length === 0) return null;
  return (
    <div>
      <h3 className="ap-h3">From project</h3>
      <p className="ap-sm env-hint-b">
        Shared by every app in this project. Names only. A variable of the same name on this app
        overrides it.
      </p>
      <ApTable
        cols={["Name", { h: "Status", cls: "r" }]}
        label="Variables inherited from the project"
      >
        {rows.map((r) => (
          <tr key={r.key}>
            <td className="key">
              <span className="ap-mono">{r.key}</span>
            </td>
            <td className="r">
              {overridden.has(r.key) ? (
                <span className="ap-chip">overridden</span>
              ) : (
                <span className="ap-sm">inherited</span>
              )}
            </td>
          </tr>
        ))}
      </ApTable>
    </div>
  );
}

type Dialog =
  | { kind: "set"; key: string; fixedKey: boolean }
  | { kind: "paste" }
  | { kind: "delete"; key: string }
  | null;

type Changed = { redeploy: string[] }; // app slugs a redeploy would pick the change up in

// Env vars for one app (with the project's inherited ones listed apart) or for
// the whole project. Keys and "Set" only: the API never returns a value.
export function EnvTable({
  slug,
  app,
  header,
}: {
  slug: string;
  app?: string;
  // The app page hands its page header over so the buttons sit in it. Without
  // it (project settings) the buttons sit in a bar above the list.
  header?: { label?: string; title: string; sub?: ReactNode };
}) {
  const scope: Scope = app ? "app" : "project";
  const access = useProjectAccess(slug);
  const qc = useQueryClient();
  const toast = useToast();
  const list = useQuery(envQuery(slug, app));
  const canEdit = access.can("env.edit");
  const canDeploy = access.can("deploy.trigger");

  const [dialog, setDialog] = useState<Dialog>(null);
  const [name, setName] = useState("");
  const [value, setValue] = useState("");
  const [pasted, setPasted] = useState("");
  const [changed, setChanged] = useState<Changed | null>(null);

  const rows = (list.data?.vars ?? []) as EnvRow[];
  const own = rows.filter((r) => r.scope === scope);
  const inherited = app ? rows.filter((r) => r.scope === "project") : [];
  const overridden = new Set(own.map((r) => r.key));

  const close = () => {
    setDialog(null);
    setName("");
    setValue("");
    setPasted("");
  };

  const refresh = () =>
    Promise.all([
      qc.invalidateQueries({ queryKey: ["project", slug, "env"] }),
      app ? qc.invalidateQueries({ queryKey: ["project", slug, "apps", app, "env"] }) : null,
    ]);

  const afterWrite = async (out: { needsRedeploy?: boolean; affectedApps?: string[] }) => {
    const apps = app ? (out.needsRedeploy ? [app] : []) : (out.affectedApps ?? []);
    setChanged(apps.length ? { redeploy: apps } : null);
    await refresh();
  };

  const save = useMutation({
    mutationFn: async (vars: Array<{ key: string; value: string }>) =>
      app
        ? unwrap(
            api.projects[":slug"].apps[":app"].env.$put({ param: { slug, app }, json: { vars } }),
          )
        : unwrap(api.projects[":slug"].env.$put({ param: { slug }, json: { vars } })),
    onSuccess: async (out, vars) => {
      toast(vars.length === 1 ? `${vars[0]?.key} saved` : `${vars.length} variables saved`);
      close();
      await afterWrite(out as { needsRedeploy?: boolean; affectedApps?: string[] });
    },
  });

  const remove = useMutation({
    mutationFn: async (key: string) =>
      app
        ? unwrap(
            api.projects[":slug"].apps[":app"].env[":key"].$delete({ param: { slug, app, key } }),
          )
        : unwrap(api.projects[":slug"].env[":key"].$delete({ param: { slug, key } })),
    onSuccess: async (out, key) => {
      toast(`${key} deleted`);
      close();
      await afterWrite(out as { needsRedeploy?: boolean; affectedApps?: string[] });
    },
  });

  const redeploy = useMutation({
    mutationFn: async (apps: string[]) => {
      for (const a of apps) await redeployApp(slug, a);
    },
    onSuccess: async () => {
      toast("Redeploy queued");
      setChanged(null);
      await qc.invalidateQueries({ queryKey: ["project", slug, "apps"] });
    },
  });

  const parsed = dialog?.kind === "paste" ? parseDotenv(pasted) : null;
  const nameProblem = dialog?.kind === "set" && !dialog.fixedKey && name ? keyProblem(name) : null;
  const dialogKey = dialog?.kind === "set" ? (dialog.fixedKey ? dialog.key : name) : "";
  const canSaveOne =
    dialog?.kind === "set" && dialogKey !== "" && !keyProblem(dialogKey) && value !== "";

  const openAdd = () => {
    save.reset();
    setName("");
    setValue("");
    setDialog({ kind: "set", key: "", fixedKey: false });
  };
  const openReplace = (key: string) => {
    save.reset();
    setValue("");
    setDialog({ kind: "set", key, fixedKey: true });
  };

  const buttons = (
    <>
      <Gated allowed={canEdit} needs={access.needs("env.edit")}>
        <Btn
          icon={<IconClipboardText {...ico} />}
          disabled={!canEdit}
          onClick={() => {
            save.reset();
            setPasted("");
            setDialog({ kind: "paste" });
          }}
        >
          Paste .env
        </Btn>
      </Gated>
      <Gated allowed={canEdit} needs={access.needs("env.edit")}>
        <Btn kind="primary" icon={<IconPlus {...ico} />} disabled={!canEdit} onClick={openAdd}>
          Add variable
        </Btn>
      </Gated>
    </>
  );

  return (
    <>
      {header && <PageHeader {...header} acts={buttons} />}
      {changed && (
        <ApBan
          tone="warn"
          acts={
            <Gated allowed={canDeploy} needs={access.needs("deploy.trigger")}>
              <Btn
                size="sm"
                kind="primary"
                icon={<IconRocket {...ico} />}
                disabled={!canDeploy}
                loading={redeploy.isPending}
                onClick={() => redeploy.mutate(changed.redeploy)}
              >
                {changed.redeploy.length > 1 ? "Redeploy all" : "Redeploy"}
              </Btn>
            </Gated>
          }
        >
          <b className="font-medium">Changes apply at the next deploy.</b>{" "}
          {!app && (
            <span className="ap-sm">
              Running now with the old values: {changed.redeploy.join(", ")}.
            </span>
          )}
          {redeploy.error && <div className="ap-err">{errorMessage(redeploy.error)}</div>}
        </ApBan>
      )}

      {!header && (
        <div className="ap-tools">
          <span className="ap-sm env-hint">
            Applied to every app in this project. An app's own variable with the same name overrides
            it.
          </span>
          {buttons}
        </div>
      )}

      <div className="rise ap-i1">
        {list.error ? (
          <ErrorBanner error={list.error} retry={() => void list.refetch()} />
        ) : !list.data ? (
          <ApTableSkeleton cols={COLS} />
        ) : own.length === 0 ? (
          <ApEmpty title="No variables yet">
            {app
              ? "Add the secrets and settings this app needs. They reach the container at the next deploy."
              : "Add values every app in this project should get."}
          </ApEmpty>
        ) : (
          <EnvList
            rows={own}
            canEdit={canEdit}
            needs={access.needs("env.edit")}
            onReplace={openReplace}
            onDelete={(key) => {
              remove.reset();
              setDialog({ kind: "delete", key });
            }}
          />
        )}
      </div>

      {app && (
        <p className="ap-note">
          Passed to the container as environment variables. To change a value, replace it. There is
          no reveal, copy or export for a stored value, by design: keys are listed so you can see
          what exists.
        </p>
      )}

      {app && <InheritedVars rows={inherited} overridden={overridden} />}

      <SideSheet
        open={dialog?.kind === "set"}
        onOpenChange={(o) => !o && close()}
        title={
          dialog?.kind === "set" && dialog.fixedKey ? `Replace ${dialog.key}` : "Add a variable"
        }
        description={
          dialog?.kind === "set" && dialog.fixedKey
            ? "The current value can't be shown. Enter the new one."
            : "The value is sealed for the agent before it is stored, and can't be read back."
        }
        footer={
          <>
            <Btn onClick={close}>Cancel</Btn>
            <Btn
              kind="primary"
              loading={save.isPending}
              disabled={!canSaveOne}
              onClick={() => save.mutate([{ key: dialogKey, value }])}
            >
              Save
            </Btn>
          </>
        }
      >
        <form
          className="ap-form-stack"
          onSubmit={(e) => {
            e.preventDefault();
            if (canSaveOne) save.mutate([{ key: dialogKey, value }]);
          }}
        >
          {dialog?.kind === "set" && !dialog.fixedKey && (
            <Field
              label="Name"
              hint={nameProblem ?? "Letters, digits and underscores"}
              error={!!nameProblem}
            >
              <TextInput
                mono
                value={name}
                maxLength={128}
                autoComplete="off"
                error={!!nameProblem}
                onChange={(e) => {
                  setName(e.target.value);
                  save.reset();
                }}
              />
            </Field>
          )}
          <Field label="Value">
            <ValueBox
              value={value}
              onChange={(e) => {
                setValue(e.target.value);
                save.reset();
              }}
            />
          </Field>
          {save.error && <Banner tone="bad">{errorMessage(save.error)}</Banner>}
        </form>
      </SideSheet>

      <SideSheet
        open={dialog?.kind === "paste"}
        onOpenChange={(o) => !o && close()}
        title="Paste a .env file"
        description="Lines like KEY=VALUE. Existing names are replaced. Only the names are shown below."
        footer={
          <>
            <Btn onClick={close}>Cancel</Btn>
            <Btn
              kind="primary"
              loading={save.isPending}
              disabled={!parsed || parsed.vars.length === 0}
              onClick={() => parsed && save.mutate(parsed.vars)}
            >
              {parsed && parsed.vars.length > 0 ? `Save ${parsed.vars.length}` : "Save"}
            </Btn>
          </>
        }
      >
        <div className="ap-form-stack">
          <Field label=".env contents">
            <ValueBox
              value={pasted}
              placeholder={"DATABASE_URL=postgres://...\nAPI_KEY=..."}
              onChange={(e) => {
                setPasted(e.target.value);
                save.reset();
              }}
            />
          </Field>
          {parsed && parsed.vars.length > 0 && (
            <div>
              <p className="ap-sm env-hint-b">
                Will save {parsed.vars.length} {parsed.vars.length === 1 ? "variable" : "variables"}
                :
              </p>
              <div className="ap-tags">
                {parsed.vars.map((v) => (
                  <span key={v.key} className="ap-chip">
                    {v.key}
                    {overridden.has(v.key) ? " (replaces)" : ""}
                  </span>
                ))}
              </div>
            </div>
          )}
          {parsed && parsed.skipped.length > 0 && (
            <Banner tone="bad">
              Skipped {parsed.skipped.length} {parsed.skipped.length === 1 ? "line" : "lines"}:{" "}
              {parsed.skipped
                .slice(0, 5)
                .map((s) => `line ${s.line} (${s.reason})`)
                .join("; ")}
              {parsed.skipped.length > 5 ? "…" : ""}
            </Banner>
          )}
          {save.error && <Banner tone="bad">{errorMessage(save.error)}</Banner>}
        </div>
      </SideSheet>

      <Modal
        open={dialog?.kind === "delete"}
        onOpenChange={(o) => !o && close()}
        title={`Delete ${dialog?.kind === "delete" ? dialog.key : ""}?`}
        description={
          app
            ? "The app stops getting this value at its next deploy. A project-level value of the same name, if any, applies again."
            : "Apps stop getting this value at their next deploy."
        }
        footer={
          <>
            <Btn onClick={close}>Cancel</Btn>
            <HoldButton
              disabled={remove.isPending}
              onConfirm={() => dialog?.kind === "delete" && remove.mutate(dialog.key)}
            >
              Hold to delete
            </HoldButton>
          </>
        }
      >
        {remove.error && <Banner tone="bad">{errorMessage(remove.error)}</Banner>}
      </Modal>
    </>
  );
}
