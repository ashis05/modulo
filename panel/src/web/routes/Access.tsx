import { IconTrash } from "@tabler/icons-react";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { useState } from "react";
import { Modal } from "../components/Dialog";
import { Select } from "../components/Select";
import { useToast } from "../components/Toast";
import {
  Avatar,
  Banner,
  Btn,
  ErrorBanner,
  ico,
  PageHeader,
  Rise,
  Table,
  TableSkeleton,
  Tag,
  TextInput,
  Time,
} from "../components/ui";
import { api, unwrap } from "../lib/api";
import { errorMessage } from "../lib/errors";
import { accessRulesQuery, meQuery, platformUsersQuery } from "../lib/queries";
import { useTitle } from "../lib/title";

const KINDS = [
  { value: "allow", label: "Allow" },
  { value: "block", label: "Block" },
];
const TYPES = [
  { value: "github_login", label: "GitHub username" },
  { value: "email", label: "Email" },
  { value: "email_domain", label: "Email domain" },
];
const MATCH_LABEL: Record<string, string> = {
  github_login: "github",
  email: "email",
  email_domain: "email domain",
};
const PLACEHOLDER: Record<string, string> = {
  github_login: "e.g. octocat",
  email: "e.g. friend@example.com",
  email_domain: "e.g. example.com",
};
const ROLES = [
  { value: "member", label: "Member" },
  { value: "admin", label: "Platform admin" },
];
const ROLE_LABEL: Record<string, string> = { member: "Member", admin: "Platform admin" };
const USER_COLS = [
  "Person",
  "Role",
  { h: "Last sign-in", cls: "hide-m" },
  { h: "Joined", cls: "hide-m" },
];
const COLS = [
  "Rule",
  { h: "Match", cls: "grow" },
  { h: "Role", cls: "hide-m" },
  { h: "Note", cls: "hide-m" },
  { h: "", cls: "r" },
];

type Kind = "allow" | "block";
type MatchType = "github_login" | "email" | "email_domain";

export function Access() {
  useTitle("Access rules");
  const qc = useQueryClient();
  const toast = useToast();
  const rules = useQuery(accessRulesQuery);
  const [kind, setKind] = useState<Kind>("allow");
  const [matchType, setMatchType] = useState<MatchType>("github_login");
  const [value, setValue] = useState("");
  const [note, setNote] = useState("");
  const [role, setRole] = useState<"member" | "admin">("member");
  const [removing, setRemoving] = useState<{ id: string; kind: string; value: string } | null>(
    null,
  );

  // Mirrors the database CHECK: admin only on an allow rule for a login or email.
  const canAdmin = kind === "allow" && matchType !== "email_domain";
  const effectiveRole = canAdmin ? role : "member";

  const users = useQuery(platformUsersQuery);
  const me = useQuery(meQuery).data;
  const [roleChange, setRoleChange] = useState<{
    id: string;
    name: string;
    to: "member" | "admin";
  } | null>(null);
  const setUserRole = useMutation({
    mutationFn: (v: { id: string; to: "member" | "admin" }) =>
      unwrap(api.admin.users[":id"].role.$put({ param: { id: v.id }, json: { role: v.to } })),
    onSuccess: async () => {
      toast("Role changed");
      setRoleChange(null);
      await qc.invalidateQueries({ queryKey: ["admin", "users"] });
    },
  });

  const refresh = () => qc.invalidateQueries({ queryKey: ["admin", "access-rules"] });

  const add = useMutation({
    mutationFn: () =>
      unwrap(
        api.admin["access-rules"].$post({
          json: {
            kind,
            matchType,
            role: effectiveRole,
            value: value.trim(),
            ...(note.trim() ? { note: note.trim() } : {}),
          },
        }),
      ),
    onSuccess: async (out) => {
      toast(
        kind === "block" && out.signedOut > 0
          ? `Rule added. ${out.signedOut} ${out.signedOut === 1 ? "person" : "people"} signed out.`
          : "Rule added",
      );
      setValue("");
      setNote("");
      await refresh();
    },
  });

  const remove = useMutation({
    mutationFn: (id: string) => unwrap(api.admin["access-rules"][":id"].$delete({ param: { id } })),
    onSuccess: async () => {
      toast("Rule removed");
      setRemoving(null);
      await refresh();
    },
  });

  return (
    <div className="pg">
      <PageHeader label="platform · sign-in" title="Access rules" sub="Who can sign in to modulo" />
      <Rise i={1}>
        <form
          className="card pad"
          style={{ marginBottom: 12 }}
          onSubmit={(e) => {
            e.preventDefault();
            if (value.trim()) add.mutate();
          }}
        >
          <div className="row" style={{ flexWrap: "wrap" }}>
            <div style={{ width: 110 }}>
              <Select
                label="Rule kind"
                value={kind}
                onValueChange={(v) => setKind(v as Kind)}
                options={KINDS}
              />
            </div>
            <div style={{ width: 170 }}>
              <Select
                label="Match on"
                value={matchType}
                onValueChange={(v) => setMatchType(v as MatchType)}
                options={TYPES}
              />
            </div>
            <div style={{ width: 150 }}>
              <Select
                label="Role"
                value={effectiveRole}
                onValueChange={(v) => setRole(v as "member" | "admin")}
                options={
                  canAdmin ? ROLES : ROLES.map((r) => ({ ...r, disabled: r.value === "admin" }))
                }
              />
            </div>
            <div style={{ flex: 1, minWidth: 160 }}>
              <TextInput
                placeholder={PLACEHOLDER[matchType]}
                aria-label="Value to match"
                value={value}
                onChange={(e) => {
                  setValue(e.target.value);
                  add.reset();
                }}
              />
            </div>
            <div style={{ minWidth: 160 }}>
              <TextInput
                placeholder="Note (optional)"
                aria-label="Note"
                maxLength={200}
                value={note}
                onChange={(e) => setNote(e.target.value)}
              />
            </div>
            <Btn type="submit" kind="primary" loading={add.isPending} disabled={!value.trim()}>
              Add rule
            </Btn>
          </div>
          <p className="muted sm" style={{ marginTop: 10 }}>
            {canAdmin
              ? "The role is given the first time someone signs in. It doesn't change people who already have an account."
              : "Platform admin is only available on an allow rule for a GitHub username or an email, not for a whole domain or a block."}
          </p>
          {add.error && (
            <p className="sm" role="alert" style={{ color: "var(--bad)", marginTop: 10 }}>
              {errorMessage(add.error)}
            </p>
          )}
        </form>
      </Rise>
      <Rise i={2}>
        {rules.error ? (
          <ErrorBanner error={rules.error} retry={() => void rules.refetch()} />
        ) : !rules.data ? (
          <TableSkeleton cols={COLS} />
        ) : (
          <Table cols={COLS} label="Access rules">
            {rules.data.rules.map((r) => (
              <tr key={r.id}>
                <td>{r.kind === "block" ? <Tag tone="bad">block</Tag> : <Tag>allow</Tag>}</td>
                <td className="grow">
                  <span className="mono">
                    {MATCH_LABEL[r.matchType] ?? r.matchType}: {r.value}
                  </span>
                </td>
                <td className="hide-m">
                  {r.role === "admin" ? (
                    <Tag tone="accent">platform admin</Tag>
                  ) : (
                    <span className="faint">member</span>
                  )}
                </td>
                <td className="hide-m">
                  <span className="muted">{r.note}</span>
                  {!r.createdBy && (
                    <span className="faint"> {r.note ? "· " : ""}set in MODULO_ADMINS</span>
                  )}
                </td>
                <td className="r">
                  <Btn
                    kind="ghost"
                    size="sm"
                    aria-label={`Remove rule ${r.kind} ${r.value}`}
                    onClick={() => {
                      remove.reset();
                      setRemoving({ id: r.id, kind: r.kind, value: r.value });
                    }}
                  >
                    <IconTrash {...ico} />
                  </Btn>
                </td>
              </tr>
            ))}
          </Table>
        )}
      </Rise>
      <Rise i={3}>
        <p className="muted sm" style={{ marginTop: 12 }}>
          Block rules beat allow rules. Blocking someone signs them out immediately.
        </p>
      </Rise>

      <Rise i={4}>
        <h2 style={{ margin: "28px 0 10px" }}>Users</h2>
        {users.error ? (
          <ErrorBanner error={users.error} retry={() => void users.refetch()} />
        ) : !users.data ? (
          <TableSkeleton cols={USER_COLS} />
        ) : (
          <Table cols={USER_COLS} label="Users">
            {users.data.users.map((u) => (
              <tr key={u.id}>
                <td>
                  <span className="row">
                    <Avatar login={u.login} image={u.image} small />
                    <span>
                      <b>{u.name}</b>
                      <span className="faint">
                        {" "}
                        @{u.login ?? "unknown"}
                        {u.id === me?.id && " · you"}
                      </span>
                    </span>
                  </span>
                </td>
                <td>
                  <div style={{ width: 160 }}>
                    <Select
                      label={`Platform role of ${u.name}`}
                      value={u.role}
                      options={ROLES}
                      onValueChange={(to) => {
                        setUserRole.reset();
                        setRoleChange({ id: u.id, name: u.name, to: to as "member" | "admin" });
                      }}
                    />
                  </div>
                </td>
                <td className="hide-m">
                  {u.lastSignInAt ? (
                    <Time iso={u.lastSignInAt} />
                  ) : (
                    <span className="faint">never</span>
                  )}
                </td>
                <td className="hide-m">
                  <Time iso={u.createdAt} />
                </td>
              </tr>
            ))}
          </Table>
        )}
        <p className="muted sm" style={{ marginTop: 12 }}>
          Platform admins manage the whole platform. Members can create projects and work in the
          projects they belong to. modulo always keeps at least one admin.
        </p>
      </Rise>

      <Modal
        open={roleChange !== null}
        onOpenChange={(o) => {
          if (!o) setRoleChange(null);
        }}
        title={`Change ${roleChange?.name ?? ""}'s platform role?`}
        description={
          roleChange &&
          (roleChange.to === "admin" ? (
            <>
              {roleChange.name} becomes a <b>{ROLE_LABEL.admin}</b>: full control of every project
              and every setting, from their next click.
            </>
          ) : (
            <>
              {roleChange.name} becomes a <b>{ROLE_LABEL.member}</b>. They lose platform-wide access
              from their next click and keep only their project roles.
            </>
          ))
        }
        footer={
          <>
            <Btn onClick={() => setRoleChange(null)}>Cancel</Btn>
            <Btn
              kind={roleChange?.to === "member" ? "danger" : "primary"}
              loading={setUserRole.isPending}
              onClick={() => roleChange && setUserRole.mutate(roleChange)}
            >
              {roleChange?.to === "admin" ? "Make admin" : "Make member"}
            </Btn>
          </>
        }
      >
        {setUserRole.error && <Banner tone="bad">{errorMessage(setUserRole.error)}</Banner>}
      </Modal>

      <Modal
        open={removing !== null}
        onOpenChange={(o) => {
          if (!o) setRemoving(null);
        }}
        title="Remove this rule?"
        description={
          removing && (
            <>
              <span className="mono">
                {removing.kind} {removing.value}
              </span>{" "}
              stops applying.{" "}
              {removing.kind === "allow"
                ? "People it let in are refused on their next click, unless another rule allows them."
                : "People it blocked can sign in again."}
            </>
          )
        }
        footer={
          <>
            <Btn onClick={() => setRemoving(null)}>Cancel</Btn>
            <Btn
              kind="danger"
              loading={remove.isPending}
              onClick={() => removing && remove.mutate(removing.id)}
            >
              Remove rule
            </Btn>
          </>
        }
      >
        {remove.error && <Banner tone="bad">{errorMessage(remove.error)}</Banner>}
      </Modal>
    </div>
  );
}
