import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { useState } from "react";
import { Modal } from "../components/Dialog";
import { PageHeader } from "../components/PageHeader";
import { useToast } from "../components/Toast";
import { Avatar, Banner, Btn, ErrorBanner, Rise, Skeleton, Time } from "../components/ui";
import { api, unwrap } from "../lib/api";
import { errorMessage } from "../lib/errors";
import { meQuery, mySessionsQuery, projectsQuery } from "../lib/queries";
import { useTitle } from "../lib/title";

// Your own sessions, as rows without tokens. The API decides what each button
// may do; ending the session in use (or all of them) sends you to sign-in.
function SessionsCard() {
  const qc = useQueryClient();
  const toast = useToast();
  const sessions = useQuery(mySessionsQuery);
  const [confirmAll, setConfirmAll] = useState(false);
  const [actionError, setActionError] = useState<string | null>(null);

  const leave = () => {
    qc.clear();
    window.location.assign("/signin");
  };

  const one = useMutation({
    mutationFn: (id: string) => unwrap(api.me.sessions[":id"].$delete({ param: { id } })),
    onSuccess: async (out) => {
      if (out.current) return leave();
      toast("Signed out");
      await qc.invalidateQueries({ queryKey: mySessionsQuery.queryKey });
    },
    onError: (err) => toast(errorMessage(err)),
  });

  const all = useMutation({
    mutationFn: () => unwrap(api.me.sessions["revoke-all"].$post()),
    onSuccess: leave,
    onError: (err) => setActionError(errorMessage(err)),
  });

  const rows = sessions.data?.sessions;

  return (
    <section className="ac-sec" aria-labelledby="ac-sessions">
      <div>
        <h2 id="ac-sessions">Sessions</h2>
        <p className="desc">Where you are signed in.</p>
      </div>
      <div>
        {sessions.error ? (
          <ErrorBanner error={sessions.error} retry={() => void sessions.refetch()} />
        ) : !rows ? (
          <div className="ac-row" aria-busy="true">
            <Skeleton w="50%" />
          </div>
        ) : (
          rows.map((s) => (
            <div key={s.id} className="ac-row">
              <div>
                <b>
                  {s.browser}
                  {s.current && <span className="ac-chip on">this browser</span>}
                </b>
                <span className="sm">
                  <span className="mono">{s.ip ?? "unknown"}</span> · signed in{" "}
                  <Time iso={s.createdAt} /> · refreshed <Time iso={s.lastRefreshedAt} />
                </span>
              </div>
              <Btn
                size="sm"
                loading={one.isPending && one.variables === s.id}
                onClick={() => one.mutate(s.id)}
              >
                Sign out
              </Btn>
            </div>
          ))
        )}
        <p className="faint sm ac-note">
          A session is refreshed when you use the panel, at most once a day, and ends after 7 days
          without use or 30 days in all. The address is the one the panel saw when you signed in.
        </p>
        <div className="ac-sf">
          <Btn
            kind="danger"
            disabled={!rows || rows.length === 0}
            onClick={() => {
              setActionError(null);
              setConfirmAll(true);
            }}
          >
            Sign out everywhere
          </Btn>
        </div>
      </div>

      <Modal
        open={confirmAll}
        onOpenChange={setConfirmAll}
        title="Sign out everywhere?"
        description="Every browser you are signed in on, this one included, is signed out. You will need to sign in again."
        footer={
          <>
            <Btn onClick={() => setConfirmAll(false)}>Cancel</Btn>
            <Btn kind="danger" loading={all.isPending} onClick={() => all.mutate()}>
              Sign out everywhere
            </Btn>
          </>
        }
      >
        {actionError && <Banner tone="bad">{actionError}</Banner>}
      </Modal>
    </section>
  );
}

// Your role in each project, from the project list the Projects page already loads.
function AccessSection() {
  const projects = useQuery(projectsQuery);
  if (projects.error || !projects.data || projects.data.projects.length === 0) return null;
  return (
    <section className="ac-sec" aria-labelledby="ac-access">
      <div>
        <h2 id="ac-access">Access</h2>
        <p className="desc">Your role in each project.</p>
      </div>
      <div>
        {projects.data.projects.map((p) => (
          <div key={p.id} className="ac-row">
            <div>
              <b>{p.name}</b>
              <span className="sm mono">{p.slug}</span>
            </div>
            <span className={p.role === "owner" ? "ac-chip on" : "ac-chip"}>
              {p.role ?? "platform admin"}
            </span>
          </div>
        ))}
      </div>
    </section>
  );
}

export function Account() {
  useTitle("Account");
  const { data: me, error, refetch } = useQuery(meQuery);

  return (
    <>
      <PageHeader
        label="signed in with github"
        title="Account"
        sub="Your profile on this panel. Access is decided per project."
      />
      {error ? (
        <ErrorBanner error={error} retry={() => void refetch()} />
      ) : (
        <>
          <Rise i={1}>
            <section className="ac-sec" aria-labelledby="ac-profile">
              <div>
                <h2 id="ac-profile">Profile</h2>
                <p className="desc">
                  Your name, username and avatar come from GitHub and refresh when you sign in.
                  Change them there.
                </p>
              </div>
              <div>
                {me ? (
                  <div className="ac-who">
                    <Avatar login={me.login} image={me.image} />
                    <div>
                      <b>{me.name}</b>
                      <span className="sm">@{me.login} · github connected</span>
                    </div>
                    <span className="sp" />
                    {me.isPlatformAdmin && <span className="ac-chip on">platform admin</span>}
                  </div>
                ) : (
                  <Skeleton w="40%" h={48} />
                )}
              </div>
            </section>
          </Rise>
          <Rise i={2}>
            <section className="ac-sec" aria-labelledby="ac-emails">
              <div>
                <h2 id="ac-emails">Emails</h2>
                <p className="desc">
                  As GitHub reported them at your last sign-in. Only verified emails count when the
                  allowlist is checked.
                </p>
              </div>
              <div>
                {me ? (
                  me.emails.length === 0 ? (
                    <p className="muted sm">GitHub reported no emails.</p>
                  ) : (
                    me.emails.map((e) => (
                      <div key={e.email} className="ac-row">
                        <b className="mono">{e.email}</b>
                        <span className={e.verified ? "ac-chip on" : "ac-chip"}>
                          {e.verified ? "verified" : "unverified"}
                        </span>
                      </div>
                    ))
                  )
                ) : (
                  <Skeleton w="50%" />
                )}
              </div>
            </section>
          </Rise>
          <Rise i={3}>
            <AccessSection />
          </Rise>
          <Rise i={4}>
            <SessionsCard />
          </Rise>
        </>
      )}
    </>
  );
}
