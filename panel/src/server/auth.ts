import { betterAuth } from "better-auth";
import { drizzleAdapter } from "better-auth/adapters/drizzle";
import { CLIENT_IP_HEADER } from "./clientip";
import { config } from "./config";
import { db, schema } from "./db";
import { SESSION_TTL } from "./sessions";
import { beforeSessionCreate, getGithubUserInfo } from "./signin";

function createAuth() {
  const cfg = config();
  return betterAuth({
    baseURL: cfg.authUrl,
    basePath: "/api/auth",
    secret: cfg.authSecret,
    trustedOrigins: [cfg.authUrl],
    telemetry: { enabled: false },
    logger: { level: cfg.isProd ? "warn" : "info", disableColors: cfg.isProd },

    // Tables come from our goose migrations; Better Auth never creates them.
    database: drizzleAdapter(db(), { provider: "pg", usePlural: true, schema }),

    socialProviders: {
      github: {
        clientId: cfg.githubClientId,
        clientSecret: cfg.githubClientSecret,
        getUserInfo: getGithubUserInfo,
        // Name, avatar and email follow GitHub at every sign-in.
        overrideUserInfoOnSignIn: true,
      },
    },

    // Every request reads the session from the database, so a blocked user
    // loses access at once. The lifetimes are set here on
    // purpose, not left to the library defaults (sessions.ts). The 30-day
    // absolute cap is ours: the gate and the SSE re-check enforce it.
    session: {
      expiresIn: SESSION_TTL.expiresInSeconds,
      updateAge: SESSION_TTL.updateAgeSeconds,
      cookieCache: { enabled: false },
    },

    account: {
      // GitHub tokens are encrypted at rest with the auth secret.
      encryptOAuthTokens: true,
      // One GitHub account per user. Never join accounts by matching email.
      accountLinking: { enabled: false },
    },

    // Where sign-in errors land, as ?error=<code>. The gate's codes are
    // not_allowlisted and blocked.
    onAPIError: { errorURL: `${cfg.authUrl}/refused` },

    advanced: {
      // Let Postgres make ids (uuidv7() defaults in the migration).
      database: { generateId: "uuid" },
      useSecureCookies: cfg.isProd,
      // Better Auth reads the client address ONLY from the header app.ts sets
      // itself (clientip.ts), never from X-Forwarded-For. Session rows and its own
      // sign-in limiter are then per client, not one bucket for cloudflared.
      ipAddress: { ipAddressHeaders: [CLIENT_IP_HEADER] },
      defaultCookieAttributes: { sameSite: "lax", httpOnly: true, secure: cfg.isProd },
    },

    databaseHooks: {
      session: {
        create: {
          before: async (session) => {
            await beforeSessionCreate(session.userId);
          },
        },
      },
    },
  });
}

export type Auth = ReturnType<typeof createAuth>;
let instance: Auth | undefined;

export function auth(): Auth {
  instance ??= createAuth();
  return instance;
}
