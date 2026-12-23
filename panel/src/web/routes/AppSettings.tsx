import { IconFileCode, IconLock, IconTrash } from "@tabler/icons-react";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { useNavigate } from "@tanstack/react-router";
import { useEffect, useState } from "react";
import { DeploymentStatus } from "../components/Deployment";
import { Modal } from "../components/Dialog";
import { Gated } from "../components/Gated";
import { HoldButton } from "../components/HoldButton";
import { useToast } from "../components/Toast";
import { Banner, Btn, Field, ico, PageHeader, TextInput } from "../components/ui";
import { useProjectAccess } from "../lib/access";
import { api, unwrap } from "../lib/api";
import { managedKeys } from "../lib/changes";
import { errorMessage } from "../lib/errors";
import { useAppHost } from "../lib/instance";
import { appQuery } from "../lib/queries";
import { useTitle } from "../lib/title";
import { domainsQuery } from "./Domains";
import { NoAccess } from "./Members";

const RANGES = {
  port: [1, 65535],
  cpuMillis: [100, 4000],
  memoryMb: [64, 4096],
  healthTimeout: [10, 300],
  releaseTimeout: [30, 1800],
} as const;

// One line, 1 to 1024 characters, no control characters (the API and modulo.yml agree). Empty
// means "no command".
// biome-ignore lint/suspicious/noControlCharactersInRegex: rejecting control characters is the point
const CONTROL = /[\u0000-\u001f\u007f-\u009f]/;
export const commandOk = (v: string) => {
  const t = v.trim();
  return t === "" || (t.length <= 1024 && !CONTROL.test(t));
};

export function AppSettings({ slug, app }: { slug: string; app: string }) {
  useTitle("Settings");
  const access = useProjectAccess(slug);
  const qc = useQueryClient();
  const toast = useToast();
  const host = useAppHost();
  const detail = useQuery(appQuery(slug, app));
  const a = detail.data;
  const domainList = useQuery(domainsQuery(slug, app));
  const releasing = domainList.data?.domains ?? [];

  const [branch, setBranch] = useState("");
  const [rootDir, setRootDir] = useState("");
  const [port, setPort] = useState("");
  const [cpu, setCpu] = useState("");
  const [mem, setMem] = useState("");
  const [healthPath, setHealthPath] = useState("");
  const [healthTimeout, setHealthTimeout] = useState("");
  const [readOnly, setReadOnly] = useState(true);
  const [releaseCmd, setReleaseCmd] = useState("");
  const [releaseTimeout, setReleaseTimeout] = useState("");
  const [rollbackCmd, setRollbackCmd] = useState("");
  const [confirmOpen, setConfirmOpen] = useState(false);
  const [typed, setTyped] = useState("");
  const navigate = useNavigate();

  useEffect(() => {
    if (!a) return;
    setBranch(a.productionBranch);
    setRootDir(a.rootDir);
    setPort(String(a.port));
    setCpu(String(a.cpuMillis));
    setMem(String(a.memoryMb));
    setHealthPath(a.healthPath ?? "");
    setHealthTimeout(String(a.healthTimeoutSeconds));
    setReadOnly(a.readOnlyRootfs);
    setReleaseCmd(a.releaseCommand ?? "");
    setReleaseTimeout(String(a.releaseTimeoutSeconds));
    setRollbackCmd(a.rollbackCommand ?? "");
  }, [a]);

  // Fields the connected modulo.yml owns are read-only here and never sent: the API would
  // refuse them (409 managed_by_file).
  const own = managedKeys(a);

  const save = useMutation({
    mutationFn: () =>
      unwrap(
        api.projects[":slug"].apps[":app"].$patch({
          param: { slug, app },
          json: {
            ...(own.branch ? {} : { productionBranch: branch.trim() }),
            ...(own.root ? {} : { rootDir: rootDir.trim() || "." }),
            ...(own.port ? {} : { port: Number(port) }),
            ...(own.cpu ? {} : { cpuMillis: Number(cpu) }),
            ...(own.memory ? {} : { memoryMb: Number(mem) }),
            ...(own.health
              ? {}
              : { healthPath: healthPath.trim() === "" ? null : healthPath.trim() }),
            ...(own.health_timeout ? {} : { healthTimeoutSeconds: Number(healthTimeout) }),
            ...(own.read_only ? {} : { readOnlyRootfs: readOnly }),
            ...(own.release ? {} : { releaseCommand: releaseCmd.trim() || null }),
            ...(own.release_timeout ? {} : { releaseTimeoutSeconds: Number(releaseTimeout) }),
            ...(own.rollback ? {} : { rollbackCommand: rollbackCmd.trim() || null }),
          },
        }),
      ),
    onSuccess: async () => {
      toast("App saved");
      await qc.invalidateQueries({ queryKey: ["project", slug, "apps"] });
    },
    // The file may have taken a field since this page loaded: show it as managed now.
    onError: () => qc.invalidateQueries({ queryKey: ["project", slug, "apps"] }),
  });

  const del = useMutation({
    mutationFn: () =>
      unwrap(
        api.projects[":slug"].apps[":app"].$delete({
          param: { slug, app },
          json: { confirm: typed },
        }),
      ),
    onSuccess: async () => {
      setConfirmOpen(false);
      toast("Deleting the app");
      await qc.invalidateQueries({ queryKey: ["project", slug, "apps"] });
      await navigate({ to: "/projects/$slug", params: { slug } });
    },
  });

  if (access.loading) return <PageHeader title="Settings" sub={app} />;
  if (!access.can("app.manage")) return <NoAccess needs={access.needs("app.manage")} />;

  const inRange = (v: string, [min, max]: readonly [number, number]) =>
    Number.isInteger(+v) && +v >= min && +v <= max;
  const rootOk = !rootDir.startsWith("/") && !rootDir.split("/").includes("..");
  // A managed field is not checked or compared: the person can't change it.
  const valid =
    (own.branch || branch.trim() !== "") &&
    (own.root || rootOk) &&
    (own.port || inRange(port, RANGES.port)) &&
    (own.cpu || inRange(cpu, RANGES.cpuMillis)) &&
    (own.memory || inRange(mem, RANGES.memoryMb)) &&
    (own.health_timeout || inRange(healthTimeout, RANGES.healthTimeout)) &&
    (own.health || healthPath.trim() === "" || /^\/\S*$/.test(healthPath.trim())) &&
    (own.release || commandOk(releaseCmd)) &&
    (own.release_timeout || inRange(releaseTimeout, RANGES.releaseTimeout)) &&
    (own.rollback || commandOk(rollbackCmd));
  const dirty =
    !!a &&
    ((!own.branch && branch.trim() !== a.productionBranch) ||
      (!own.root && (rootDir.trim() || ".") !== a.rootDir) ||
      (!own.port && +port !== a.port) ||
      (!own.cpu && +cpu !== a.cpuMillis) ||
      (!own.memory && +mem !== a.memoryMb) ||
      (!own.health && (healthPath.trim() || null) !== a.healthPath) ||
      (!own.health_timeout && +healthTimeout !== a.healthTimeoutSeconds) ||
      (!own.read_only && readOnly !== a.readOnlyRootfs) ||
      (!own.release && (releaseCmd.trim() || null) !== a.releaseCommand) ||
      (!own.release_timeout && +releaseTimeout !== a.releaseTimeoutSeconds) ||
      (!own.rollback && (rollbackCmd.trim() || null) !== a.rollbackCommand));

  const num = (
    label: string,
    hint: string,
    v: string,
    set: (s: string) => void,
    r: readonly [number, number],
    managed?: boolean,
  ) =>
    managed ? (
      <ManagedField label={label} value={v} />
    ) : (
      <Field label={label} hint={hint} error={!inRange(v, r)}>
        <TextInput
          mono
          inputMode="numeric"
          value={v}
          error={!inRange(v, r)}
          onChange={(e) => {
            set(e.target.value);
            save.reset();
          }}
        />
      </Field>
    );

  const cur = a?.currentDeployment;
  return (
    <>
      <PageHeader
        label="app"
        title="Settings"
        sub={
          <>
            {a && <DeploymentStatus status={cur?.status} />}
            <span className="ap-mono">{host(app)}</span>
          </>
        }
      />
      {a?.configSourceId && (
        <Banner tone="info" icon={<IconFileCode {...ico} />}>
          <b>Part of this app is managed by modulo.yml.</b> Settings the file writes are read-only
          here. Change them in the file. Everything else you can still edit.
        </Banner>
      )}
      <form
        className="ap-fs"
        onSubmit={(e) => {
          e.preventDefault();
          if (valid && dirty) save.mutate();
        }}
      >
        <section className="ap-sec rise ap-i1">
          <div>
            <h2>General</h2>
            <p className="desc">The app's name and which branch triggers a production deploy.</p>
          </div>
          <div>
            <Field label="Slug" hint="Slugs can't be changed. It's the app's hostname.">
              <div className="input mono locked">
                {app}
                <span className="sp" />
                <IconLock {...ico} aria-hidden="true" />
              </div>
            </Field>
            {own.branch ? (
              <ManagedField label="Production branch" value={branch} />
            ) : (
              <Field label="Production branch">
                <TextInput
                  mono
                  value={branch}
                  onChange={(e) => {
                    setBranch(e.target.value);
                    save.reset();
                  }}
                />
              </Field>
            )}
          </div>
        </section>
        <section className="ap-sec rise ap-i2">
          <div>
            <h2>Build</h2>
            <p className="desc">
              Railpack detects the runtime. Set only what it gets wrong. Changes apply from the next
              deploy.
            </p>
          </div>
          <div>
            <div className="ap-two">
              {own.root ? (
                <ManagedField label="Root directory" value={rootDir} />
              ) : (
                <Field
                  label="Root directory"
                  error={!rootOk}
                  hint={rootOk ? undefined : "Use a relative path without .."}
                >
                  <TextInput
                    mono
                    value={rootDir}
                    error={!rootOk}
                    onChange={(e) => {
                      setRootDir(e.target.value);
                      save.reset();
                    }}
                  />
                </Field>
              )}
              {num("Port", "1 to 65535", port, setPort, RANGES.port, own.port)}
            </div>
            {own.health ? (
              <ManagedField label="Health check path" value={healthPath || "TCP check"} />
            ) : (
              <Field
                label="Health check path"
                error={healthPath.trim() !== "" && !healthPath.trim().startsWith("/")}
                hint="Leave empty to check that the port accepts connections. A path (like /healthz) must answer 2xx or 3xx."
              >
                <TextInput
                  mono
                  placeholder="/healthz"
                  value={healthPath}
                  onChange={(e) => {
                    setHealthPath(e.target.value);
                    save.reset();
                  }}
                />
              </Field>
            )}
            {num(
              "Start timeout (seconds)",
              "10 to 300",
              healthTimeout,
              setHealthTimeout,
              RANGES.healthTimeout,
              own.health_timeout,
            )}
          </div>
        </section>
        <section className="ap-sec rise ap-i3">
          <div>
            <h2>Resources and limits</h2>
            <p className="desc">
              Everything gets a limit; the hardening below is fixed. New limits apply from the next
              deploy.
            </p>
          </div>
          <div>
            <div className="ap-two">
              {num("CPU (millicores)", "100 to 4000", cpu, setCpu, RANGES.cpuMillis, own.cpu)}
              {num("Memory (MB)", "64 to 4096", mem, setMem, RANGES.memoryMb, own.memory)}
            </div>
            <div className="ap-trow">
              <div>
                <b id="ro-label">Read-only filesystem</b>
                <span className="ap-sm">
                  {own.read_only ? (
                    <ManagedNote />
                  ) : (
                    'Turn off only if the app fails with "read-only file system".'
                  )}
                </span>
              </div>
              <button
                type="button"
                role="switch"
                aria-checked={readOnly}
                aria-label="Read-only filesystem"
                aria-disabled={own.read_only || undefined}
                disabled={own.read_only}
                className="ap-tgl"
                onClick={() => {
                  setReadOnly(!readOnly);
                  save.reset();
                }}
              />
            </div>
            <dl className="ap-ro">
              <dt>user</dt>
              <dd>non-root</dd>
              <dt>capabilities</dt>
              <dd>drop ALL · no-new-privileges</dd>
              <dt>network</dt>
              <dd>its own project network only</dd>
              <dt>ports</dt>
              <dd>none published</dd>
            </dl>
            <p className="ap-sm ap-after-card">
              Changing these queues no deploy. Redeploy to apply them.
            </p>
          </div>
        </section>
        <section className="ap-sec rise ap-i3">
          <div>
            <h2>Release</h2>
            <p className="desc">
              A command that runs once per deploy, before the new version starts. Changes apply from
              the next deploy.
            </p>
          </div>
          <div>
            {own.release ? (
              <ManagedField label="Release command" value={releaseCmd || "none"} />
            ) : (
              <Field
                label="Release command"
                error={!commandOk(releaseCmd)}
                hint={
                  commandOk(releaseCmd)
                    ? "Runs once per deploy, before the new version starts; not run on rollback; must be safe to run twice. Don't put secrets in it, use environment variables. Leave empty for none."
                    : "One line, up to 1024 characters, no control characters."
                }
              >
                <TextInput
                  mono
                  placeholder="npx prisma migrate deploy"
                  value={releaseCmd}
                  error={!commandOk(releaseCmd)}
                  onChange={(e) => {
                    setReleaseCmd(e.target.value);
                    save.reset();
                  }}
                />
              </Field>
            )}
            {num(
              "Release timeout (seconds)",
              "30 to 1800",
              releaseTimeout,
              setReleaseTimeout,
              RANGES.releaseTimeout,
              own.release_timeout,
            )}
            {own.rollback ? (
              <ManagedField label="Rollback command" value={rollbackCmd || "none"} />
            ) : (
              <Field
                label="Rollback command"
                error={!commandOk(rollbackCmd)}
                hint={
                  commandOk(rollbackCmd)
                    ? 'Runs in the live version\'s image when "Undo last migration" is used. Leave empty if your tool has no down command (Prisma has none).'
                    : "One line, up to 1024 characters, no control characters."
                }
              >
                <TextInput
                  mono
                  placeholder="npx knex migrate:rollback"
                  value={rollbackCmd}
                  error={!commandOk(rollbackCmd)}
                  onChange={(e) => {
                    setRollbackCmd(e.target.value);
                    save.reset();
                  }}
                />
              </Field>
            )}
            <p className="ap-sm ap-after-card">
              Saving queues no deploy. The new command applies from the next deploy.
            </p>
          </div>
        </section>
        <div className="ap-sf ap-sf-form rise ap-i3">
          {save.error && (
            <p className="ap-err ap-err-grow" role="alert">
              {errorMessage(save.error)}
            </p>
          )}
          <Btn type="submit" kind="primary" loading={save.isPending} disabled={!valid || !dirty}>
            Save
          </Btn>
        </div>
      </form>
      <section className="ap-sec danger rise ap-i3">
        <div>
          <h2>Danger zone</h2>
          <p className="desc">
            Needs the admin role. Deleting asks you to type the name and hold the button.
          </p>
        </div>
        <div>
          <div className="ap-dz">
            <div>
              <b>Delete app</b>
              <span className="ap-sm">
                {a?.status === "deleting"
                  ? "Deleting…"
                  : "This stops the app, removes its route, images, builds and env vars. It can't be undone."}
                {a?.configSourceId && (
                  <>
                    {" "}
                    This app is in modulo.yml: it comes back on the next push unless you remove it
                    from the file too.
                  </>
                )}
              </span>
            </div>
            <Gated allowed={access.can("app.manage")} needs={access.needs("app.manage")}>
              <Btn
                kind="danger"
                icon={<IconTrash {...ico} />}
                disabled={a?.status === "deleting"}
                onClick={() => {
                  setTyped("");
                  del.reset();
                  setConfirmOpen(true);
                }}
              >
                Delete app
              </Btn>
            </Gated>
          </div>
        </div>
      </section>
      <Modal
        open={confirmOpen}
        onOpenChange={setConfirmOpen}
        title={`Delete ${app}?`}
        description="This stops the app, removes its route, images, builds and env vars. It can't be undone."
        footer={
          <>
            <Btn onClick={() => setConfirmOpen(false)}>Cancel</Btn>
            <HoldButton disabled={typed !== app || del.isPending} onConfirm={() => del.mutate()}>
              Hold to delete app
            </HoldButton>
          </>
        }
      >
        {a?.configSourceId && (
          <div className="ap-gap-b">
            <Banner tone="run">
              This app is in <span className="mono">modulo.yml</span>. It comes back on the next
              push unless you remove it from the file too.
            </Banner>
          </div>
        )}
        {releasing.length > 0 && (
          <p className="ap-sm ap-gap-b">
            These domains are released:{" "}
            {releasing.map((d, i) => (
              <span key={d.id}>
                {i > 0 && ", "}
                <span className="mono">{d.hostname}</span>
              </span>
            ))}
            .
          </p>
        )}
        <Field label={`Type ${app} to confirm`}>
          <TextInput
            mono
            value={typed}
            autoComplete="off"
            onChange={(e) => setTyped(e.target.value)}
          />
        </Field>
        {del.error && (
          <div className="ap-after-card">
            <Banner tone="bad">{errorMessage(del.error)}</Banner>
          </div>
        )}
      </Modal>
    </>
  );
}

function ManagedNote() {
  return (
    <span className="chg-managed">
      <IconLock {...ico} aria-hidden="true" />
      Managed by modulo.yml
    </span>
  );
}

// A field the file owns: its value, locked, with the reason. Not an input, so it can't be edited.
function ManagedField({ label, value }: { label: string; value: string }) {
  return (
    <Field label={label} hint={<ManagedNote />}>
      <div className="input mono locked">
        {value}
        <span className="sp" />
        <IconLock {...ico} aria-hidden="true" />
      </div>
    </Field>
  );
}
