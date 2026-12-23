import { useMutation, useQueryClient } from "@tanstack/react-query";
import { useNavigate } from "@tanstack/react-router";
import { api, unwrap } from "../lib/api";
import { useToast } from "./Toast";
import { cx } from "./ui";

// Deployment statuses reuse the status shapes from the design system, so
// colour is never the only signal.
const SHAPE: Record<string, { cls: string; label: string }> = {
  queued: { cls: "queued", label: "Queued" },
  deploying: { cls: "building", label: "Deploying" },
  live: { cls: "ready", label: "Live" },
  superseded: { cls: "cancelled", label: "Superseded" },
  failed: { cls: "failed", label: "Failed" },
  cancelled: { cls: "cancelled", label: "Cancelled" },
};

export function DeploymentStatus({
  status,
  pill,
}: {
  status: string | null | undefined;
  pill?: boolean;
}) {
  if (!status) return <span className="faint sm">No deployment yet</span>;
  const s = SHAPE[status] ?? { cls: "queued", label: status };
  return (
    <span className={cx("st", s.cls, pill && "pill")}>
      <i aria-hidden="true" />
      {s.label}
    </span>
  );
}

const TRIGGER: Record<string, string> = {
  push: "Push",
  manual: "Manual",
  redeploy: "Redeploy",
  rollback: "Promote",
};
export const triggerLabel = (t: string) => TRIGGER[t] ?? t;

// A failed deploy that mentions a read-only filesystem gets a plain hint.
export const errorHint = (error: string | null) =>
  error && /read-only file ?system/i.test(error)
    ? "The app tried to write to a read-only filesystem. Turn off “Read-only filesystem” in the app settings, then redeploy."
    : null;

// Redeploy: the live image again, with the current env vars.
export function useRedeploy(slug: string, app: string) {
  const qc = useQueryClient();
  const toast = useToast();
  const navigate = useNavigate();
  return useMutation({
    mutationFn: () =>
      unwrap(
        api.projects[":slug"].apps[":app"].deployments.$post({
          param: { slug, app },
          json: { action: "redeploy" },
        }),
      ),
    onSuccess: async (d) => {
      if ("requested" in d) {
        await qc.invalidateQueries({ queryKey: ["project", slug, "changes"] });
        toast("Waiting for approval");
        return;
      }
      await qc.invalidateQueries({ queryKey: ["project", slug, "apps", app] });
      toast("Redeploy queued");
      await navigate({
        to: "/projects/$slug/apps/$app/deployments/$id",
        params: { slug, app, id: d.id },
      });
    },
  });
}

// Promote: run an earlier deployment's image again.
export function usePromote(slug: string, app: string) {
  const qc = useQueryClient();
  const toast = useToast();
  const navigate = useNavigate();
  return useMutation({
    mutationFn: (id: string) =>
      unwrap(
        api.projects[":slug"].apps[":app"].deployments[":id"].promote.$post({
          param: { slug, app, id },
        }),
      ),
    onSuccess: async (d) => {
      if ("requested" in d) {
        await qc.invalidateQueries({ queryKey: ["project", slug, "changes"] });
        toast("Waiting for approval");
        return;
      }
      await qc.invalidateQueries({ queryKey: ["project", slug, "apps", app] });
      toast("Promote queued");
      await navigate({
        to: "/projects/$slug/apps/$app/deployments/$id",
        params: { slug, app, id: d.id },
      });
    },
  });
}
