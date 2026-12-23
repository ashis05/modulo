import { useMutation, useQueryClient } from "@tanstack/react-query";
import { useState } from "react";
import {
  accessErrorMessage,
  type DbAccessState,
  dbAccessApi,
  dbAccessQuery,
  useRefetchWhile,
} from "../lib/queries";
import { Modal } from "./Dialog";
import { useToast } from "./Toast";
import { Banner, Btn, Table, Tag, Time } from "./ui";

// "Everyone with a login", for desktop access. Only owners and platform
// admins get `all` from the API (it is null for everyone else), and this
// renders nothing without it, so a viewer or a developer sees nothing here. The
// API refuses the calls anyway. `user` in these rows is the person's GitHub login.

const COLS = ["Person", "Level", "Window", { h: "Ends", cls: "hide-m" }, { h: "", cls: "r" }];

export function DbAccessList({
  slug,
  db,
  state,
  heading = true,
}: {
  slug: string;
  db: string;
  state: DbAccessState;
  // The Connect page shows this list under its own content and needs the heading; the Access
  // page has a header already.
  heading?: boolean;
}) {
  const qc = useQueryClient();
  const toast = useToast();
  // A close was accepted (202): keep refetching until that window is gone.
  const [closing, setClosing] = useState<string | null>(null);
  const refresh = () => qc.invalidateQueries({ queryKey: dbAccessQuery(slug, db).queryKey });
  const close = useMutation({
    mutationFn: (wid: string) => dbAccessApi.closeWindow(slug, db, wid),
    onMutate: (wid: string) => setClosing(wid),
    onSuccess: () => {
      toast("Closing the window. Live sessions end.");
      return refresh();
    },
  });

  // Removal accepted (202): keep refetching until that login is gone.
  const [confirm, setConfirm] = useState<{ userId: string; name: string } | null>(null);
  const [removed, setRemoved] = useState<string | null>(null);
  const remove = useMutation({
    mutationFn: (userId: string) => dbAccessApi.deleteLogin(slug, db, userId),
    onSuccess: (_d, userId) => {
      setRemoved(userId);
      setConfirm(null);
      toast("Removing the login");
      return refresh();
    },
  });

  const all = state.all;
  const stillOpen = !!closing && !!all?.windows.some((w) => w.id === closing);
  const stillThere = !!removed && !!all?.logins.some((l) => l.user_id === removed);
  useRefetchWhile(slug, db, stillOpen || stillThere);
  if (!all) return null;
  const openFor = (loginId: string) =>
    all.windows.find(
      (w) => w.login_id === loginId && (w.status === "open" || w.status === "requested"),
    );

  return (
    <>
      {heading && (
        <div className="sec">
          <h2 className="label">everyone with a login</h2>
          <span className="muted sm">Owners and admins see this</span>
        </div>
      )}
      {(close.error ?? remove.error) && (
        <Banner tone="bad">{accessErrorMessage(close.error ?? remove.error)}</Banner>
      )}
      {all.logins.length === 0 ? (
        <p className="muted sm">Nobody has made a login for this database yet.</p>
      ) : (
        <Table cols={COLS} label="Logins for this database" stack>
          {all.logins.map((l) => {
            const w = openFor(l.id);
            const me = l.id === state.login?.id;
            return (
              <tr key={l.id}>
                <td>
                  <b>{l.user ?? l.role_name}</b> {me && <Tag>you</Tag>}
                  <div className="mono muted sm">{l.role_name}</div>
                </td>
                <td>
                  <Tag>{l.access}</Tag>
                </td>
                <td>
                  <span className={w ? "st ready" : "st queued"}>
                    <i aria-hidden="true" />
                    {w ? (w.status === "open" ? "open" : "opening") : "closed"}
                  </span>
                </td>
                <td className="hide-m muted">
                  {w ? <Time iso={w.expires_at} /> : <span className="faint">n/a</span>}
                </td>
                <td className="r">
                  {w && (
                    <Btn
                      kind="ghost"
                      size="sm"
                      loading={closing === w.id}
                      onClick={() => close.mutate(w.id)}
                    >
                      Close
                    </Btn>
                  )}
                  {l.user_id && !me && (
                    <Btn
                      kind="ghost"
                      size="sm"
                      loading={removed === l.user_id}
                      onClick={() =>
                        setConfirm({ userId: l.user_id as string, name: l.user ?? l.role_name })
                      }
                    >
                      Remove login
                    </Btn>
                  )}
                </td>
              </tr>
            );
          })}
        </Table>
      )}
      <Modal
        open={confirm !== null}
        onOpenChange={(o) => !o && setConfirm(null)}
        title="Remove this login?"
        description={`${confirm?.name ?? "This person"}'s login for this database is removed and any open window ends. They can make a new one later.`}
        footer={
          <>
            <Btn onClick={() => setConfirm(null)}>Cancel</Btn>
            <Btn
              kind="danger"
              loading={remove.isPending}
              onClick={() => confirm && remove.mutate(confirm.userId)}
            >
              Remove login
            </Btn>
          </>
        }
      />
    </>
  );
}
