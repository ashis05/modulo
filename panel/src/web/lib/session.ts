import { ApiFailure } from "./errors";

export type SessionTarget = "/signin" | "/refused";
export type SessionSearch = { error?: string; reason?: "expired" };
type Nav = (to: SessionTarget, search?: SessionSearch) => void;

// True once /api/me has answered 200 in this page load. After that, a 401 means
// the session ended while the panel was open (expired, signed out elsewhere),
// so the sign-in page says so. A 401 from /api/me on first load is just "not
// signed in yet" and goes to plain /signin.
let established = false;

export function markSessionEstablished() {
  established = true;
}

export function resetSessionForTests() {
  established = false;
}

// A 401 from any call ends the session on screen. `refused` means the gate
// turned a signed-in user away (blocked or removed from the allowlist), so
// their next click lands on the refused page.
export function handleSessionError(err: unknown, go: Nav) {
  if (!(err instanceof ApiFailure) || err.status !== 401) return;
  if (err.code === "refused") go("/refused", { error: err.reason ?? "not_allowlisted" });
  else if (established) go("/signin", { reason: "expired" });
  else go("/signin");
}

// The search string for a redirect, as the router's history wants it.
export function sessionHref(to: SessionTarget, search?: SessionSearch) {
  const q = new URLSearchParams();
  if (search?.error) q.set("error", search.error);
  if (search?.reason) q.set("reason", search.reason);
  const s = q.toString();
  return s ? `${to}?${s}` : to;
}
