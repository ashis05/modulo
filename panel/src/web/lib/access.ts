import { useQuery } from "@tanstack/react-query";
import { projectMeQuery, projectQuery } from "./queries";

// The caller's permissions in one project, for disabling controls only.
// The API still refuses anything the caller shouldn't do.
export function useProjectAccess(slug: string) {
  // An empty slug (the navbar outside a project) asks for nothing.
  const project = useQuery({ ...projectQuery(slug), enabled: slug !== "" });
  const me = useQuery({ ...projectMeQuery(slug), enabled: slug !== "" });
  const actions = me.data?.actions as readonly string[] | undefined;
  const minRole = me.data?.minRole as Record<string, string> | undefined;
  return {
    project: project.data,
    role: me.data?.role ?? null,
    loading: me.isPending,
    error: me.error ?? project.error,
    // Until /me answers, nothing is allowed; buttons start disabled.
    can: (action: string) => !!actions?.includes(action),
    needs: (action: string) => minRole?.[action],
  };
}
