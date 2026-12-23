import { Navigate } from "@tanstack/react-router";
import { INSTALL_RETURN_KEY } from "./NewApp";

// The GitHub App's Setup URL. GitHub sends the browser here after the App is
// installed. The installation itself is recorded from the webhook, so this
// page only returns the user to where they were.
export function GithubInstalled() {
  const slug = sessionStorage.getItem(INSTALL_RETURN_KEY);
  sessionStorage.removeItem(INSTALL_RETURN_KEY);
  if (slug) return <Navigate to="/projects/$slug/apps/new" params={{ slug }} replace />;
  return <Navigate to="/projects" replace />;
}
