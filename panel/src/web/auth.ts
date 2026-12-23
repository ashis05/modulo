import { createAuthClient } from "better-auth/react";

export const authClient = createAuthClient();

export function signInWithGithub() {
  return authClient.signIn.social({
    provider: "github",
    callbackURL: "/",
    // The gate's refusals arrive here as ?error=not_allowlisted|blocked.
    errorCallbackURL: "/refused",
  });
}

export function signOut() {
  return authClient.signOut();
}
