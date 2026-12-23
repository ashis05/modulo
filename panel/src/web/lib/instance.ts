import { appHostFor } from "@shared/hostname";
import { type InstanceInfo, instanceSchema } from "@shared/instance";
import { queryOptions, useQuery } from "@tanstack/react-query";
import { api, unwrap } from "./api";
import { PRODUCT } from "./brand";

// What this install is called and where its apps live, from server config.
// It only changes with the server's environment, so it is fetched once.
export const instanceQuery = queryOptions({
  queryKey: ["instance"],
  queryFn: async () => instanceSchema.parse(await unwrap(api.instance.$get())),
  staleTime: Number.POSITIVE_INFINITY,
});

// The shell route waits for this query, so inside the shell `data` is there;
// the fallback only covers the first render of a test or a story.
const FALLBACK: InstanceInfo = {
  name: PRODUCT,
  appDomain: "",
  appHostTemplate: "{app}-app.{zone}",
  githubAppInstallUrl: null,
};

export function useInstance(): InstanceInfo {
  return useQuery(instanceQuery).data ?? FALLBACK;
}

// The public hostname of an app on this instance (APP_HOST_TEMPLATE).
// `slug` may be a placeholder such as "<app>" for a hint.
export function appHost(
  slug: string,
  instance: Pick<InstanceInfo, "appDomain" | "appHostTemplate">,
): string {
  return instance.appDomain ? appHostFor(instance.appHostTemplate, slug, instance.appDomain) : slug;
}

// Hook form of appHost: `const host = useAppHost(); host("my-app")`.
export function useAppHost(): (slug: string) => string {
  const instance = useInstance();
  return (slug) => appHost(slug, instance);
}
