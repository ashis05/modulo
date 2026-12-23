import { IconCheck, IconInfoCircle, IconLock, IconUserPlus } from "@tabler/icons-react";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { useState } from "react";
import { Modal } from "../components/Dialog";
import { HoldButton } from "../components/HoldButton";
import { Select } from "../components/Select";
import { useToast } from "../components/Toast";
import {
  Avatar,
  Banner,
  Btn,
  dateLabel,
  Empty,
  ErrorBanner,
  ico,
  PageHeader,
  Rise,
  TableSkeleton,
  Tag,
  TextInput,
  Time,
} from "../components/ui";
import { useProjectAccess } from "../lib/access";
import { api, unwrap } from "../lib/api";
import { errorMessage } from "../lib/errors";
import { invitesQuery, membersQuery, meQuery } from "../lib/queries";
import { ROLES, type Role } from "../lib/roles";
import { useTitle } from "../lib/title";

// hc types the route param from the per-field validator only, so :slug is cast away.
const COLS = ["Person", "Role", { h: "Joined", cls: "hide-m" }, { h: "", cls: "r" }];

export function NoAccess({ needs }: { needs?: string }) {
  return (
    <Empty icon={<IconLock {...ico} className="ico lg" />} title="You can't open this page">
      It needs the <b>{needs ?? "admin"}</b> role in this project. Ask a project admin if you need
      access.
    </Empty>
  );
}

// The lowest role that can do each thing, from MIN_ROLE in server/permissions.ts, grouped the
// way the table shows them (a group takes the strictest of its actions). Display only.
const PERMS: [string, Role][] = [
  ["See apps, logs and metrics", "viewer"],
  ["Deploy and roll back", "developer"],
  ["Set environment variables (write-only)", "developer"],
  ["Run read-only console statements", "developer"],
  ["Run write statements and rotate database keys", "admin"],
  ["Back up and restore", "admin"],
  ["Manage apps, domains, members and Cloudflare", "admin"],
  ["Delete databases and the project", "owner"],
];

type Pending =
  | { kind: "role"; userId: string; name: string; from: string; to: Role }
  | { kind: "remove"; userId: string; name: string }
  | { kind: "revoke"; id: string; login: string }
  | { kind: "signout"; userId: string; name: string };

export function Members({ slug }: { slug: string }) {
  useTitle("Members");
  const access = useProjectAccess(slug);
  const qc = useQueryClient();
  const toast = useToast();
  const { data: me } = useQuery(meQuery);
  const allowed = access.can("member.manage");
  const members = useQuery({ ...membersQuery(slug), enabled: allowed });
  const invites = useQuery({ ...invitesQuery(slug), enabled: allowed });

  const [login, setLogin] = useState("");
  const [inviteRole, setInviteRole] = useState<Role>("developer");
  const [pending, setPending] = useState<Pending | null>(null);
  const [actionError, setActionError] = useState<string | null>(null);

  const refresh = () =>
    Promise.all([
      qc.invalidateQueries({ queryKey: ["project", slug, "members"] }),
      qc.invalidateQueries({ queryKey: ["project", slug, "invites"] }),
    ]);

  // Only an owner (or a platform admin) can hand out or change the owner role.
  const canGrantOwner = access.role === "owner" || !!me?.isPlatformAdmin;
  const roleOptions = ROLES.map((r) => ({
    value: r,
    label: r,
    disabled: r === "owner" && !canGrantOwner,
  }));

  const invite = useMutation({
    mutationFn: () =>
      unwrap(
        api.projects[":slug"].invites.$post({
          param: { slug },
          json: { login: login.trim().replace(/^@/, ""), role: inviteRole },
        }),
      ),
    onSuccess: async (out) => {
      const who = login.trim().replace(/^@/, "");
      toast(out.status === "added" ? `@${who} is now a member` : `Invite sent to @${who}`);
      setLogin("");
      await refresh();
    },
  });

  const act = useMutation({
    mutationFn: async (p: Pending) => {
      if (p.kind === "role") {
        await unwrap(
          api.projects[":slug"].members[":userId"].$patch({
            param: { slug, userId: p.userId } as { userId: string },
            json: { role: p.to },
          }),
        );
      } else if (p.kind === "remove") {
        await unwrap(
          api.projects[":slug"].members[":userId"].$delete({
            param: { slug, userId: p.userId } as { userId: string },
          }),
        );
      } else if (p.kind === "signout") {
        // Account-level: ends this person's sessions in every project.
        await unwrap(api.admin.users[":id"].sessions.revoke.$post({ param: { id: p.userId } }));
      } else {
        await unwrap(
          api.projects[":slug"].invites[":id"].$delete({
            param: { slug, id: p.id } as { id: string },
          }),
        );
      }
      return p;
    },
    onSuccess: async (p) => {
      toast(
        p.kind === "role"
          ? `${p.name} is now ${p.to === "admin" || p.to === "owner" ? "an" : "a"} ${p.to}`
          : p.kind === "remove"
            ? `${p.name} was removed`
            : p.kind === "signout"
              ? `${p.name} was signed out everywhere`
              : `Invite for @${p.login} revoked`,
      );
      setPending(null);
      setActionError(null);
      await refresh();
    },
    onError: (err) => setActionError(errorMessage(err)),
  });

  if (access.loading) return <PageHeader title="Members" />;
  if (!allowed) return <NoAccess needs={access.needs("member.manage")} />;

  const count = (members.data?.members.length ?? 0) + (invites.data?.invites.length ?? 0);
  const err = members.error ?? invites.error;

  return (
    <div className="pg">
      <PageHeader
        label={`${slug} · can(user, project, action)`}
        title="Members"
        sub={
          members.data
            ? `Roles apply to every app and database in this project. ${members.data.members.length} people.`
            : "Roles apply to every app and database in this project."
        }
      />
      <Rise i={1}>
        <form
          className="pg-invite"
          onSubmit={(e) => {
            e.preventDefault();
            if (login.trim()) invite.mutate();
          }}
        >
          <div className="pg-invite-f">
            <TextInput
              icon={<IconUserPlus {...ico} />}
              placeholder="GitHub username"
              aria-label="GitHub username to invite"
              value={login}
              onChange={(e) => {
                setLogin(e.target.value);
                invite.reset();
              }}
            />
          </div>
          <div className="pg-invite-r">
            <Select
              label="Role for the invite"
              value={inviteRole}
              onValueChange={(v) => setInviteRole(v as Role)}
              options={roleOptions}
            />
          </div>
          <Btn type="submit" kind="primary" loading={invite.isPending} disabled={!login.trim()}>
            Send invite
          </Btn>
          {invite.error && (
            <p className="sm pg-invite-err" role="alert">
              {errorMessage(invite.error)}
            </p>
          )}
        </form>
      </Rise>
      <Rise i={2}>
        {err ? (
          <ErrorBanner
            error={err}
            retry={() => {
              void members.refetch();
              void invites.refetch();
            }}
          />
        ) : !members.data || !invites.data ? (
          <TableSkeleton cols={COLS} />
        ) : count === 0 ? null : (
          <ul className="pg-panel" aria-label="Members and pending invites">
            {members.data.members.map((m) => {
              const isMe = m.userId === me?.id;
              const locked = m.role === "owner" && !canGrantOwner;
              return (
                <li key={m.userId} className="pg-row members">
                  <div className="pg-who">
                    <Avatar login={m.login} image={m.image} />
                    <div>
                      <b>{m.name}</b>
                      <span className="pg-sm">
                        @{m.login} · github{isMe && " · you"}
                      </span>
                    </div>
                  </div>
                  <div>
                    <Select
                      label={`Role of ${m.name}`}
                      value={m.role}
                      disabled={locked}
                      options={roleOptions}
                      onValueChange={(to) => {
                        setActionError(null);
                        setPending({
                          kind: "role",
                          userId: m.userId,
                          name: m.name,
                          from: m.role,
                          to: to as Role,
                        });
                      }}
                    />
                  </div>
                  <span className="pg-sm">joined {dateLabel(m.joinedAt)}</span>
                  <span className="cell-act">
                    {me?.isPlatformAdmin && (
                      <Btn
                        kind="ghost"
                        size="sm"
                        onClick={() => {
                          setActionError(null);
                          setPending({ kind: "signout", userId: m.userId, name: m.name });
                        }}
                      >
                        Sign out this user
                      </Btn>
                    )}
                    <Btn
                      kind="ghost"
                      size="sm"
                      disabled={locked}
                      onClick={() => {
                        setActionError(null);
                        setPending({ kind: "remove", userId: m.userId, name: m.name });
                      }}
                    >
                      Remove
                    </Btn>
                  </span>
                </li>
              );
            })}
            {invites.data.invites.map((i) => (
              <li key={i.id} className="pg-row members dim">
                <div className="pg-who">
                  <Avatar login={i.login} />
                  <div>
                    <b>@{i.login}</b>
                    <span className="pg-sm">
                      invite pending · sent <Time iso={i.createdAt} />
                    </span>
                  </div>
                </div>
                <div>
                  <Tag>{i.role}</Tag>
                </div>
                <span className="pg-sm">not accepted</span>
                <span className="cell-act">
                  <Btn
                    kind="ghost"
                    size="sm"
                    onClick={() => {
                      setActionError(null);
                      setPending({ kind: "revoke", id: i.id, login: i.login });
                    }}
                  >
                    Revoke
                  </Btn>
                </span>
              </li>
            ))}
          </ul>
        )}
      </Rise>
      <Rise i={3}>
        <div className="pg-sec">
          <span className="label">roles</span>
        </div>
        <div className="pg-panel pg-mxwrap">
          <table className="pg-mx" aria-label="What each role can do">
            <thead>
              <tr>
                <th scope="col">Action</th>
                {[...ROLES].reverse().map((r) => (
                  <th key={r} scope="col">
                    {r}
                  </th>
                ))}
              </tr>
            </thead>
            <tbody>
              {PERMS.map(([label, min]) => (
                <tr key={label}>
                  <td>{label}</td>
                  {[...ROLES].reverse().map((r) => (
                    <td key={r}>
                      {ROLES.indexOf(r) >= ROLES.indexOf(min) ? (
                        <IconCheck {...ico} aria-label="allowed" role="img" />
                      ) : (
                        <span className="no" title="not allowed">
                          —
                        </span>
                      )}
                    </td>
                  ))}
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      </Rise>

      <Modal
        open={pending !== null}
        onOpenChange={(o) => {
          if (!o) setPending(null);
        }}
        title={
          pending?.kind === "role"
            ? `Change ${pending.name}'s role?`
            : pending?.kind === "remove"
              ? `Remove ${pending.name}?`
              : pending?.kind === "signout"
                ? `Sign ${pending.name} out everywhere?`
                : `Revoke the invite for @${pending?.kind === "revoke" ? pending.login : ""}?`
        }
        description={
          pending?.kind === "role" ? (
            <>
              {pending.name} will go from <b>{pending.from}</b> to <b>{pending.to}</b> in this
              project.
            </>
          ) : pending?.kind === "remove" ? (
            "They lose access to this project straight away."
          ) : pending?.kind === "signout" ? (
            `Every browser ${pending.name} is signed in on is signed out, in all projects. They can sign in again unless a rule blocks them.`
          ) : (
            "The link stops working. You can invite them again later."
          )
        }
        footer={
          <>
            <Btn onClick={() => setPending(null)}>Cancel</Btn>
            {pending?.kind === "role" ? (
              <Btn
                kind="primary"
                loading={act.isPending}
                onClick={() => pending && act.mutate(pending)}
              >
                Change role
              </Btn>
            ) : (
              <HoldButton
                className="danger"
                disabled={act.isPending}
                onConfirm={() => pending && act.mutate(pending)}
              >
                {pending?.kind === "remove"
                  ? "Hold to remove"
                  : pending?.kind === "signout"
                    ? "Hold to sign out"
                    : "Hold to revoke"}
              </HoldButton>
            )}
          </>
        }
      >
        {actionError ? (
          <Banner tone="bad">{actionError}</Banner>
        ) : (
          <Banner tone="info" icon={<IconInfoCircle {...ico} />}>
            <span className="sm">This change is recorded in the audit log.</span>
          </Banner>
        )}
      </Modal>
    </div>
  );
}
