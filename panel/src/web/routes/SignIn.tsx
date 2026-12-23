import { useState } from "react";
import { signInWithGithub } from "../auth";
import { AuthFrame, GithubGlyph } from "../components/AuthBrand";
import { useTitle } from "../lib/title";

// Signed out. Says only "modulo": GET /api/instance needs a session, so this page never calls it.
// `?reason=expired` is set by the 401 handler (lib/session.ts) after a session ends mid-use.
export function SignIn() {
  useTitle("Sign in");
  const [waiting, setWaiting] = useState(false);
  const expired = new URLSearchParams(window.location.search).get("reason") === "expired";
  return (
    <AuthFrame labelledBy="si-h" role={expired ? "status" : undefined}>
      {expired && (
        <div className="si-st warn">
          <span className="si-dot warn" />
          Signed out
        </div>
      )}
      <h1 id="si-h">{expired ? "Your session expired" : "Sign in to modulo"}</h1>
      <p className="si-p">
        {expired
          ? "Sessions end after 30 days, or when you sign out on another device. Sign in again to carry on."
          : "modulo signs in with GitHub only. There is no password to remember."}
      </p>
      <button
        type="button"
        className="btn si-btn"
        disabled={waiting}
        aria-busy={waiting || undefined}
        onClick={() => {
          setWaiting(true);
          void signInWithGithub();
        }}
      >
        {waiting ? (
          <>
            <span className="si-spin" aria-hidden="true" />
            <span>Redirecting to GitHub…</span>
          </>
        ) : (
          <>
            <GithubGlyph />
            <span>Continue with GitHub</span>
          </>
        )}
      </button>
      {!expired && <p className="si-note">Only invited accounts can get in.</p>}
    </AuthFrame>
  );
}
