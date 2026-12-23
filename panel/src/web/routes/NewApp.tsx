import { IconBrandGithub, IconLock, IconRefresh, IconSearch } from "@tabler/icons-react";
import { type UseQueryResult, useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { useNavigate } from "@tanstack/react-router";
import { useState } from "react";
import { signOut } from "../auth";
import { useToast } from "../components/Toast";
import {
  Backlink,
  Banner,
  Btn,
  cx,
  Empty,
  Field,
  ico,
  PageHeader,
  Rise,
  Skeleton,
  Tag,
  TextInput,
} from "../components/ui";
import { useProjectAccess } from "../lib/access";
import { api, unwrap } from "../lib/api";
import { ApiFailure, errorMessage } from "../lib/errors";
import { useAppHost, useInstance } from "../lib/instance";
import { reposQuery } from "../lib/queries";
import { slugError, slugify } from "../lib/slug";
import { useTitle } from "../lib/title";
import { NoAccess } from "./Members";

// Where /github/installed sends the user back to after installing the App.
export const INSTALL_RETURN_KEY = "modulo:install-return";

const STEPS = ["Repository", "Settings", "Review"];
const RESERVED = ["modulo", "edge", "www", "api", "s3"];

export type Repo = {
  repoId: number;
  fullName: string;
  private: boolean;
  defaultBranch: string;
  alreadyUsedBy: string[];
};

export function NewApp({ slug }: { slug: string }) {
  const appHost = useAppHost();
  useTitle("New app");
  const access = useProjectAccess(slug);
  const qc = useQueryClient();
  const navigate = useNavigate();
  const toast = useToast();

  const [step, setStep] = useState(0);
  const [refresh, setRefresh] = useState(false);
  const [filter, setFilter] = useState("");
  const [repo, setRepo] = useState<Repo | null>(null);
  const [name, setName] = useState("");
  const [appSlug, setAppSlug] = useState("");
  const [slugTouched, setSlugTouched] = useState(false);
  const [branch, setBranch] = useState("");
  const [rootDir, setRootDir] = useState(".");
  const [port, setPort] = useState("8080");
  const [cpu, setCpu] = useState("500");
  const [mem, setMem] = useState("256");

  const allowed = access.can("app.manage");
  const repos = useQuery({ ...reposQuery(slug, refresh), enabled: allowed });

  const create = useMutation({
    mutationFn: () =>
      unwrap(
        api.projects[":slug"].apps.$post({
          param: { slug },
          json: {
            name: name.trim(),
            slug: appSlug,
            repoId: (repo as Repo).repoId,
            productionBranch: branch.trim(),
            rootDir: rootDir.trim() || ".",
            port: Number(port),
            cpuMillis: Number(cpu),
            memoryMb: Number(mem),
          },
        }),
      ),
    onSuccess: async (app) => {
      await qc.invalidateQueries({ queryKey: ["project", slug, "apps"] });
      toast(`App ${app.slug} created`);
      await navigate({ to: "/projects/$slug/apps/$app", params: { slug, app: app.slug } });
    },
    onError: (err) => {
      if (err instanceof ApiFailure && err.code === "slug_taken") setStep(1);
    },
  });

  if (access.loading) return <PageHeader title="New app" sub={slug} />;
  if (!allowed) return <NoAccess needs={access.needs("app.manage")} />;

  const pick = (r: Repo) => {
    setRepo(r);
    if (!branch || !slugTouched) setBranch(r.defaultBranch);
    if (!name) {
      const base = r.fullName.split("/")[1] ?? "";
      setName(base);
      if (!slugTouched) setAppSlug(slugify(base));
    }
    setStep(1);
  };

  const taken = create.error instanceof ApiFailure && create.error.code === "slug_taken";
  const slugProblem =
    taken && create.error
      ? errorMessage(create.error)
      : appSlug && RESERVED.includes(appSlug)
        ? "That slug is reserved."
        : appSlug
          ? slugError(appSlug)
          : null;
  const nums = [
    { v: port, min: 1, max: 65535 },
    { v: cpu, min: 100, max: 4000 },
    { v: mem, min: 64, max: 4096 },
  ];
  const numsOk = nums.every(({ v, min, max }) => Number.isInteger(+v) && +v >= min && +v <= max);
  const rootOk = !rootDir.startsWith("/") && !rootDir.split("/").includes("..");
  const settingsOk =
    name.trim() !== "" &&
    appSlug !== "" &&
    !slugProblem &&
    branch.trim() !== "" &&
    numsOk &&
    rootOk;

  return (
    <div className="pg">
      <Backlink to={`/projects/${slug}`}>Apps</Backlink>
      <PageHeader label={`${slug} · github`} title="New app" />
      <div className="steps">
        {STEPS.map((s, i) => (
          <div
            key={s}
            className={cx(i < step && "done", i === step && "now")}
            aria-current={i === step ? "step" : undefined}
          >
            {i + 1}. {s}
          </div>
        ))}
      </div>

      {step === 0 && (
        <Rise i={1}>
          <RepoStep
            repos={repos}
            filter={filter}
            setFilter={setFilter}
            onPick={pick}
            slug={slug}
            onRefresh={() => (refresh ? void repos.refetch() : setRefresh(true))}
          />
        </Rise>
      )}

      {step === 1 && repo && (
        <Rise i={1}>
          <form
            className="card pad"
            style={{ maxWidth: 640 }}
            onSubmit={(e) => {
              e.preventDefault();
              if (settingsOk) setStep(2);
            }}
          >
            <div className="stack" style={{ gap: 16 }}>
              <p className="muted sm">
                Repository <b className="mono">{repo.fullName}</b>
              </p>
              <Field label="Name">
                <TextInput
                  value={name}
                  maxLength={80}
                  autoFocus
                  onChange={(e) => {
                    setName(e.target.value);
                    if (!slugTouched) setAppSlug(slugify(e.target.value));
                    create.reset();
                  }}
                />
              </Field>
              <Field
                label="Slug"
                error={!!slugProblem}
                hint={
                  slugProblem ?? (
                    <>
                      Served at <span className="mono">{appHost(appSlug || "<slug>")}</span>. Unique
                      across modulo and can't be changed later.
                    </>
                  )
                }
              >
                <TextInput
                  mono
                  value={appSlug}
                  maxLength={40}
                  error={!!slugProblem}
                  onChange={(e) => {
                    setSlugTouched(true);
                    setAppSlug(e.target.value);
                    create.reset();
                  }}
                />
              </Field>
              <Field label="Production branch" hint="Pushes to this branch trigger a build.">
                <TextInput mono value={branch} onChange={(e) => setBranch(e.target.value)} />
              </Field>
              <Field
                label="Root directory"
                error={!rootOk}
                hint={
                  rootOk
                    ? "Where the app lives in the repo. Use . for the root."
                    : "Use a relative path without .."
                }
              >
                <TextInput mono value={rootDir} onChange={(e) => setRootDir(e.target.value)} />
              </Field>
              <div className="grid g3">
                <NumField
                  label="Port"
                  hint="1 to 65535"
                  value={port}
                  set={setPort}
                  min={1}
                  max={65535}
                />
                <NumField
                  label="CPU (millicores)"
                  hint="100 to 4000"
                  value={cpu}
                  set={setCpu}
                  min={100}
                  max={4000}
                />
                <NumField
                  label="Memory (MB)"
                  hint="64 to 4096"
                  value={mem}
                  set={setMem}
                  min={64}
                  max={4096}
                />
              </div>
              <p className="muted sm">
                Build mode: <b>Auto</b>. Dockerfile if there is one, else Railpack.
              </p>
              <div className="row">
                <Btn onClick={() => setStep(0)}>Back</Btn>
                <Btn type="submit" kind="primary" disabled={!settingsOk}>
                  Review
                </Btn>
              </div>
            </div>
          </form>
        </Rise>
      )}

      {step === 2 && repo && (
        <Rise i={1}>
          <div className="card pad" style={{ maxWidth: 640 }}>
            <dl className="kv">
              <dt>Repository</dt>
              <dd className="mono">{repo.fullName}</dd>
              <dt>Name</dt>
              <dd>{name}</dd>
              <dt>Address</dt>
              <dd className="mono">{appHost(appSlug)}</dd>
              <dt>Branch</dt>
              <dd className="mono">{branch}</dd>
              <dt>Root directory</dt>
              <dd className="mono">{rootDir || "."}</dd>
              <dt>Port</dt>
              <dd className="mono">{port}</dd>
              <dt>Limits</dt>
              <dd className="mono">
                {cpu} mCPU, {mem} MB
              </dd>
            </dl>
            {create.error && !taken && (
              <div style={{ marginTop: 16 }}>
                <Banner tone="bad">{errorMessage(create.error)}</Banner>
              </div>
            )}
            <div className="row" style={{ marginTop: 16 }}>
              <Btn onClick={() => setStep(1)}>Back</Btn>
              <Btn kind="primary" loading={create.isPending} onClick={() => create.mutate()}>
                Create app
              </Btn>
            </div>
            <p className="faint sm" style={{ marginTop: 12 }}>
              Creating the app doesn't build it. The next push to {branch} does, or press "Build
              again" on the app page.
            </p>
          </div>
        </Rise>
      )}
    </div>
  );
}

function NumField({
  label,
  hint,
  value,
  set,
  min,
  max,
}: {
  label: string;
  hint: string;
  value: string;
  set: (v: string) => void;
  min: number;
  max: number;
}) {
  const bad = !(Number.isInteger(+value) && +value >= min && +value <= max);
  return (
    <Field label={label} hint={hint} error={bad}>
      <TextInput
        mono
        inputMode="numeric"
        value={value}
        error={bad}
        onChange={(e) => set(e.target.value)}
      />
    </Field>
  );
}

export function RepoStep({
  repos,
  filter,
  setFilter,
  onPick,
  onRefresh,
  slug,
}: {
  repos: UseQueryResult<{ repos: Repo[]; installUrl: string | null }>;
  filter: string;
  setFilter: (v: string) => void;
  onPick: (r: Repo) => void;
  onRefresh: () => void;
  slug: string;
}) {
  // The link comes from server config. When no GitHub App slug is set there is
  // no link to show, and the button is hidden.
  const instance = useInstance();
  const installUrl = repos.data ? repos.data.installUrl : instance.githubAppInstallUrl;
  const install = installUrl ? (
    <a
      className="btn"
      href={installUrl}
      onClick={() => sessionStorage.setItem(INSTALL_RETURN_KEY, slug)}
    >
      <IconBrandGithub {...ico} />
      Install or configure the GitHub App
    </a>
  ) : null;

  if (repos.isPending) {
    return (
      <div className="card pad" aria-busy="true">
        <Skeleton w="40%" />
        <Skeleton w="70%" h={12} mt={14} />
        <Skeleton w="60%" h={12} mt={10} />
      </div>
    );
  }
  if (repos.error) {
    const reauth = repos.error instanceof ApiFailure && repos.error.code === "reauth_required";
    return (
      <Banner
        tone="bad"
        acts={
          reauth ? (
            <Btn
              size="sm"
              onClick={() => void signOut().then(() => window.location.assign("/signin"))}
            >
              Sign out
            </Btn>
          ) : (
            <Btn size="sm" onClick={onRefresh}>
              Try again
            </Btn>
          )
        }
      >
        <b>Couldn't load your repositories.</b> {errorMessage(repos.error)}
      </Banner>
    );
  }

  const q = filter.trim().toLowerCase();
  const list = (repos.data?.repos ?? []).filter((r) => r.fullName.toLowerCase().includes(q));

  if ((repos.data?.repos.length ?? 0) === 0) {
    return (
      <Empty
        icon={<IconBrandGithub {...ico} className="ico lg" />}
        title="No repos yet"
        action={
          <div className="row" style={{ justifyContent: "center" }}>
            {install}
            <Btn icon={<IconRefresh {...ico} />} onClick={onRefresh} loading={repos.isFetching}>
              Refresh
            </Btn>
          </div>
        }
      >
        No repos yet. modulo is still syncing your GitHub App installation, or the App isn't
        installed on that repo.
      </Empty>
    );
  }

  return (
    <div className="card">
      <div className="card-h">
        <TextInput
          icon={<IconSearch {...ico} />}
          placeholder="Search repositories"
          aria-label="Search repositories"
          value={filter}
          onChange={(e) => setFilter(e.target.value)}
          style={{ flex: 1 }}
        />
        <Btn
          icon={<IconRefresh {...ico} />}
          aria-label="Refresh the list"
          title="Refresh the list"
          onClick={onRefresh}
          loading={repos.isFetching}
        />
      </div>
      <div>
        {list.length === 0 && <p className="faint sm card-b">No repository matches "{filter}".</p>}
        {list.map((r) => (
          <button
            key={r.repoId}
            type="button"
            className="lg-step"
            style={{
              width: "100%",
              background: "none",
              border: 0,
              color: "inherit",
              textAlign: "left",
            }}
            onClick={() => onPick(r)}
          >
            <span className="mono">{r.fullName}</span>
            {r.private && <IconLock {...ico} aria-label="Private" />}
            {r.alreadyUsedBy.length > 0 && <Tag>used by {r.alreadyUsedBy.join(", ")}</Tag>}
            <span className="d">{r.defaultBranch}</span>
          </button>
        ))}
      </div>
      {install && <div className="card-b faint sm">Don't see your repo? {install}</div>}
    </div>
  );
}
