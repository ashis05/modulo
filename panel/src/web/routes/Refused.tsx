import { useState } from "react";
import { signOut } from "../auth";
import { AuthFrame } from "../components/AuthBrand";
import { useTitle } from "../lib/title";

const COPY = {
  not_allowlisted: {
    title: "You are not on the invite list",
    body: "That GitHub account has not been invited to this modulo. Ask the person who runs this modulo to add your GitHub username, then try again.",
  },
  blocked: {
    title: "Your access has been removed",
    body: "A platform admin removed access for this account. If you think this is a mistake, contact them.",
  },
  other: {
    title: "Sign-in didn't work",
    body: "Something went wrong while signing in with GitHub. Try again.",
  },
} as const;

// The gate's refusal (`/refused?error=`). `login` is the GitHub login the user signed in as, shown
// only when the API supplies it (today it does not, so the router passes none).
export function Refused({ error, login }: { error?: string; login?: string }) {
  useTitle("Access refused");
  const [busy, setBusy] = useState(false);
  const key = error === "blocked" || error === "not_allowlisted" ? error : "other";
  const copy = COPY[key];
  return (
    <AuthFrame labelledBy="si-h" role="alert">
      <div className="si-st bad">
        <span className="si-dot bad" />
        Access denied
      </div>
      <h1 id="si-h">{copy.title}</h1>
      <p className="si-p">
        {login && key === "not_allowlisted" && (
          <>
            You signed in as <span className="mono">@{login}</span>.{" "}
          </>
        )}
        {copy.body}
      </p>
      <button
        type="button"
        className="btn si-btn"
        disabled={busy}
        aria-busy={busy || undefined}
        onClick={async () => {
          setBusy(true);
          try {
            await signOut();
          } finally {
            window.location.assign("/signin");
          }
        }}
      >
        {key === "other" ? "Try again" : "Try another GitHub account"}
      </button>
    </AuthFrame>
  );
}
