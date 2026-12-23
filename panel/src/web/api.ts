import type { AppType } from "@server/app";
import { hc } from "hono/client";

// Typed API client. A change to a server route breaks this build, which is
// the point: the web app and the API can't drift apart.
export const api = hc<AppType>("/").api;
