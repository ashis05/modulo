import { IconBrandGithub, IconPlug, IconPlugOff } from "@tabler/icons-react";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { useState } from "react";
import { api, unwrap } from "../lib/api";
import { clip, type FileProblem, parseProblems, SOURCE_STATUS } from "../lib/changes";
import { errorMessage } from "../lib/errors";
import { configSourcesQuery, reposQuery } from "../lib/queries";
import { type Repo, RepoStep } from "../routes/NewApp";
import { Modal } from "./Dialog";
import { Gated } from "./Gated";
import { useToast } from "./Toast";
import { Banner, Btn, Field, ico, Skeleton, TextInput, Time } from "./ui";

// Connect a repo on the project's Overview: a repo and branch whose modulo.yml
// declares apps and databases. Everything from the file (problems, messages) is plain text.

export type SourceRow = {
  id: string;
  repoFullName: string;
  branch: string;
  status: string;
  problems: unknown;
  lastCommitSha: string | null;
  lastSyncedAt: string | Date | null;
  connectedByLogin?: string | null;
};

const STATUS_NOTE: Record<string, string> = {
  waiting: "modulo has not read the file yet.",
  ok: "The file is read and valid.",
  invalid: "The file has problems, so nothing from it is applied. Fix them and push.",
  missing:
    "There is no modulo.yml at the repo root on this branch. Nothing was removed. Add the file and push.",
};

export function SourceCard({
  source,
  onDisconnect,
  canDisconnect,
  needs,
}: {
  source: SourceRow;
  onDisconnect: () => void;
  canDisconnect: boolean;
  needs?: string;
}) {
  const st = SOURCE_STATUS[source.status] ?? { label: source.status, tone: "mute" as const };
  const problems: FileProblem[] = parseProblems(source.problems);
  const cls =
    st.tone === "ok"
      ? "ready"
      : st.tone === "bad"
        ? "failed"
        : st.tone === "run"
          ? "queued"
          : "cancelled";
  return (
    <div className="ap-card chg-src">
      <div className="top">
        <div>
          <div className="ap-mono">
            {clip(source.repoFullName, 100)}
            <span className="ap-mute">@{clip(source.branch, 60)}</span>
          </div>
        </div>
        <span className={`st ${cls}`}>
          <i aria-hidden="true" />
          {st.label}
        </span>
      </div>
      <p className="ap-sm">{STATUS_NOTE[source.status] ?? ""}</p>
      <dl className="ap-kv ap-kv-flush">
        <dt>last commit</dt>
        <dd className="ap-mono">
          {source.lastCommitSha ? source.lastCommitSha.slice(0, 7) : "none read yet"}
          {source.lastSyncedAt && (
            <span className="ap-mute">
              {" "}
              · <Time iso={source.lastSyncedAt} />
            </span>
          )}
        </dd>
      </dl>
      {problems.length > 0 && (
        <div>
          <div className="ap-label">problems in the file</div>
          <ul className="chg-problems" aria-label="Problems in modulo.yml">
            {problems.map((p, i) => (
              // biome-ignore lint/suspicious/noArrayIndexKey: a static list of strings
              <li key={i}>
                <span className="chg-line">{p.line ? `line ${p.line}` : "file"}</span>
                <span>{p.message}</span>
              </li>
            ))}
          </ul>
        </div>
      )}
      <div>
        <Gated allowed={canDisconnect} needs={needs}>
          <Btn
            size="sm"
            icon={<IconPlugOff {...ico} />}
            disabled={!canDisconnect}
            onClick={onDisconnect}
          >
            Disconnect
          </Btn>
        </Gated>
      </div>
    </div>
  );
}

export function ConnectedRepos({
  slug,
  canConnect,
  needs,
}: {
  slug: string;
  canConnect: boolean;
  needs?: string;
}) {
  const list = useQuery(configSourcesQuery(slug));
  const [connecting, setConnecting] = useState(false);
  const [leaving, setLeaving] = useState<SourceRow | null>(null);
  const sources = (list.data?.sources ?? []) as SourceRow[];

  return (
    <>
      <div className="pg-sec">
        <span className="label">03 / 03 · repository files</span>
        <Gated allowed={canConnect} needs={needs}>
          <Btn
            size="sm"
            icon={<IconPlug {...ico} />}
            disabled={!canConnect}
            onClick={() => setConnecting(true)}
          >
            Connect a repo
          </Btn>
        </Gated>
      </div>
      {list.error ? (
        <Banner tone="bad">{errorMessage(list.error)}</Banner>
      ) : list.isPending ? (
        <Skeleton w="100%" h={80} />
      ) : sources.length === 0 ? (
        <div className="pg-empty">
          No repo is connected. Connect one and its <span className="mono">modulo.yml</span> can
          declare this project's apps and databases.
        </div>
      ) : (
        <div className="ap-stack">
          {sources.map((s) => (
            <SourceCard
              key={s.id}
              source={s}
              canDisconnect={canConnect}
              needs={needs}
              onDisconnect={() => setLeaving(s)}
            />
          ))}
        </div>
      )}
      {connecting && <ConnectDialog slug={slug} onClose={() => setConnecting(false)} />}
      <DisconnectDialog slug={slug} source={leaving} onClose={() => setLeaving(null)} />
    </>
  );
}

function ConnectDialog({ slug, onClose }: { slug: string; onClose: () => void }) {
  const qc = useQueryClient();
  const toast = useToast();
  const [refresh, setRefresh] = useState(false);
  const [filter, setFilter] = useState("");
  const [repo, setRepo] = useState<Repo | null>(null);
  const [branch, setBranch] = useState("");
  const repos = useQuery(reposQuery(slug, refresh));

  const connect = useMutation({
    mutationFn: () =>
      unwrap(
        api.projects[":slug"]["config-sources"].$post({
          param: { slug },
          json: { repoId: (repo as Repo).repoId, branch: branch.trim() },
        }),
      ),
    onSuccess: async () => {
      toast("Repo connected. Reading modulo.yml");
      await qc.invalidateQueries({ queryKey: ["project", slug, "config-sources"] });
      onClose();
    },
  });

  return (
    <Modal
      open
      onOpenChange={(o) => !o && onClose()}
      wide={!repo}
      title="Connect a repo"
      description={
        repo
          ? undefined
          : "Pick the repository whose modulo.yml should declare this project's apps."
      }
      footer={
        repo ? (
          <>
            <Btn
              onClick={() => {
                connect.reset();
                setRepo(null);
              }}
            >
              Back
            </Btn>
            <Btn
              kind="primary"
              icon={<IconBrandGithub {...ico} />}
              loading={connect.isPending}
              disabled={branch.trim() === ""}
              onClick={() => connect.mutate()}
            >
              Connect
            </Btn>
          </>
        ) : (
          <Btn onClick={onClose}>Cancel</Btn>
        )
      }
    >
      {repo ? (
        <div className="stack">
          <p className="sm">
            Repository <b className="mono">{clip(repo.fullName, 100)}</b>
          </p>
          <Field
            label="Branch"
            hint="Pushes to this branch are read. Usually the production branch."
          >
            <TextInput
              mono
              value={branch}
              autoFocus
              onChange={(e) => {
                setBranch(e.target.value);
                connect.reset();
              }}
            />
          </Field>
          <Banner tone="info">
            <b>It applies straight away.</b> The <span className="mono">modulo.yml</span> on this
            branch is read as soon as you connect, and applied with your rights as an admin: it can
            create, change and remove apps and link databases without another approval. Later pushes
            by members wait for approval.
          </Banner>
          {connect.error && <Banner tone="bad">{errorMessage(connect.error)}</Banner>}
        </div>
      ) : (
        <RepoStep
          repos={repos}
          filter={filter}
          setFilter={setFilter}
          slug={slug}
          onRefresh={() => (refresh ? void repos.refetch() : setRefresh(true))}
          onPick={(r) => {
            setRepo(r);
            setBranch(r.defaultBranch);
          }}
        />
      )}
    </Modal>
  );
}

function DisconnectDialog({
  slug,
  source,
  onClose,
}: {
  slug: string;
  source: SourceRow | null;
  onClose: () => void;
}) {
  const qc = useQueryClient();
  const toast = useToast();
  const leave = useMutation({
    mutationFn: () =>
      unwrap(
        api.projects[":slug"]["config-sources"][":id"].$delete({
          param: { slug, id: (source as SourceRow).id },
        }),
      ),
    onSuccess: async () => {
      toast("Repo disconnected");
      await Promise.all([
        qc.invalidateQueries({ queryKey: ["project", slug, "config-sources"] }),
        qc.invalidateQueries({ queryKey: ["project", slug, "apps"] }),
        qc.invalidateQueries({ queryKey: ["project", slug, "changes"] }),
      ]);
      onClose();
    },
  });
  return (
    <Modal
      open={!!source}
      onOpenChange={(o) => {
        if (!o) {
          leave.reset();
          onClose();
        }
      }}
      title={`Disconnect ${clip(source?.repoFullName, 80)}?`}
      description="Apps and their settings stay as they are. The file stops managing them, so you can change them in the panel again. A request from this repo that is still waiting is dropped."
      footer={
        <>
          <Btn onClick={onClose}>Cancel</Btn>
          <Btn kind="danger" loading={leave.isPending} onClick={() => leave.mutate()}>
            Disconnect
          </Btn>
        </>
      }
    >
      {leave.error && <Banner tone="bad">{errorMessage(leave.error)}</Banner>}
    </Modal>
  );
}
