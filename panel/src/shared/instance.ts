import { z } from "zod";

// GET /api/instance: what this install is called and where its apps live.
// Public settings only: no secrets, no paths. Shared by the server (which
// parses what it sends) and the web app (which parses what it gets).
export const instanceSchema = z.object({
  name: z.string(),
  appDomain: z.string(),
  // APP_HOST_TEMPLATE, e.g. "{app}-app.{zone}": where an app is served.
  appHostTemplate: z.string(),
  githubAppInstallUrl: z.string().nullable(),
});

export type InstanceInfo = z.infer<typeof instanceSchema>;
