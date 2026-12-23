import { Hono } from "hono";
import { instanceSchema } from "../../shared/instance";
import { githubAppInstallUrl, instance } from "../config";
import { type Env, requireUser } from "../middleware";
import { limit } from "../ratelimit";

// Instance settings for the web app (name, app domain, GitHub App link). It is
// instance data, not project data, so there is no can() project action; a
// signed-in user is enough, and the sign-in page never calls it (it shows only
// the product name). Read from the environment on each call.
export const instanceRoutes = new Hono<Env>().get(
  "/instance",
  requireUser(),
  limit("instance", "user"),
  (c) => {
    const i = instance();
    return c.json(
      instanceSchema.parse({
        name: i.name,
        appDomain: i.appDomain,
        appHostTemplate: i.appHostTemplate,
        githubAppInstallUrl: githubAppInstallUrl(),
      }),
    );
  },
);
