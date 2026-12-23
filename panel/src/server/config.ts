import { readFileSync } from "node:fs";
import { DEFAULT_APP_HOST_TEMPLATE, parseAppHostTemplate } from "../shared/hostname";
import { type TrustedProxies, trustedFromEnv } from "./clientip";

// Panel configuration. Secrets come from files named in *_FILE variables
// (production) or from plain variables (development and tests only).

const isProd = process.env.NODE_ENV === "production";

function secret(name: string): string {
  const file = process.env[`${name}_FILE`];
  if (file) {
    const value = readFileSync(file, "utf8").trim();
    if (!value) throw new Error(`${name}_FILE points at an empty file`);
    return value;
  }
  if (isProd) throw new Error(`${name}_FILE is required in production`);
  const value = process.env[name];
  if (!value) throw new Error(`${name} (or ${name}_FILE) is not set`);
  return value;
}

function plain(name: string, fallback?: string): string {
  const value = process.env[name] ?? fallback;
  if (value === undefined || value === "") throw new Error(`${name} is not set`);
  return value;
}

// Instance settings. Read from the environment on every call (not cached), so a
// changed variable shows up without a rebuild and tests can set them first.
// APP_DOMAIN is required in production (and checked at startup by config());
// outside production it falls back to example.com so `make dev` works.
export type Instance = Readonly<{
  name: string;
  appDomain: string;
  // APP_HOST_TEMPLATE: where an app is served; {app} is the slug, {zone} is appDomain.
  appHostTemplate: string;
  githubAppSlug: string | null;
}>;

export function instance(): Instance {
  const isProduction = process.env.NODE_ENV === "production";
  const domain = (process.env.APP_DOMAIN ?? "").trim().toLowerCase();
  if (!domain && isProduction) {
    throw new Error("APP_DOMAIN is not set: set it in .env (the domain apps are served under)");
  }
  const template =
    (process.env.APP_HOST_TEMPLATE ?? "").trim().toLowerCase() || DEFAULT_APP_HOST_TEMPLATE;
  const bad = parseAppHostTemplate(template);
  if (typeof bad === "string")
    throw new Error(`APP_HOST_TEMPLATE ${JSON.stringify(template)} ${bad}`);
  return {
    name: process.env.INSTANCE_NAME?.trim() || "modulo",
    appDomain: domain || "example.com",
    appHostTemplate: template,
    githubAppSlug: process.env.GITHUB_APP_SLUG?.trim() || null,
  };
}

// The name family of NEW databases and the role family inside them. The
// default is modulo; keep it in step with
// the agent's DATABASE_NAME_PREFIX and DATABASE_ROLE_PREFIX. The database triggers
// (migrations 00013 and 00014) apply them to the next row inserted in the same
// transaction. Same rule as the SQL: lowercase letters and digits, at most 16.
export type DatabaseFamilies = Readonly<{ name: string; role: string }>;

export function databaseFamilies(): DatabaseFamilies {
  const read = (key: string): string => {
    const v = (process.env[key] ?? "").trim();
    if (!v) return "modulo";
    if (!/^[a-z][a-z0-9]{0,15}$/.test(v))
      throw new Error(
        `${key} must be lowercase letters and digits, starting with a letter (at most 16)`,
      );
    return v;
  };
  return { name: read("DATABASE_NAME_PREFIX"), role: read("DATABASE_ROLE_PREFIX") };
}

// The prefix a backup target gets when the form leaves it empty. The
// column default in the database is not used (an existing target keeps the prefix it was saved with).
export function defaultBackupPrefix(): string {
  const v = (process.env.BACKUP_DEFAULT_PREFIX ?? "").trim();
  if (!v) return "modulo/";
  if (v.length > 128 || !/^[A-Za-z0-9._-]+(\/[A-Za-z0-9._-]+)*\/$/.test(v) || v.includes("..")) {
    throw new Error(
      "BACKUP_DEFAULT_PREFIX must look like modulo/ (letters, digits, . _ -, ending in /)",
    );
  }
  return v;
}

// Where users install or configure the GitHub App; null when the slug is unset.
export function githubAppInstallUrl(): string | null {
  const slug = instance().githubAppSlug;
  return slug ? `https://github.com/apps/${encodeURIComponent(slug)}/installations/new` : null;
}

function databaseUrl(): string {
  const url = new URL(plain("DATABASE_URL"));
  // In production the password lives in a file, not in the URL.
  const pwFile = process.env.DATABASE_PASSWORD_FILE;
  if (pwFile) url.password = encodeURIComponent(readFileSync(pwFile, "utf8").trim());
  return url.toString();
}

function loginList(value: string | undefined): ReadonlySet<string> {
  return new Set(
    (value ?? "")
      .split(",")
      .map((s) => s.trim().toLowerCase())
      .filter(Boolean),
  );
}

export type Config = Readonly<{
  isProd: boolean;
  databaseUrl: string;
  authSecret: string;
  authUrl: string;
  githubClientId: string;
  githubClientSecret: string;
  githubWebhookSecret: string;
  admins: ReadonlySet<string>;
  // Peers whose CF-Connecting-IP is believed (CIDR list; empty = trust none).
  trustedProxies: TrustedProxies;
}>;

let cached: Config | undefined;

// Read lazily so tests can set the environment first.
export function config(): Config {
  cached ??= {
    isProd,
    databaseUrl: databaseUrl(),
    authSecret: secret("BETTER_AUTH_SECRET"),
    authUrl: plain("BETTER_AUTH_URL"),
    githubClientId: secret("GITHUB_CLIENT_ID"),
    githubClientSecret: secret("GITHUB_CLIENT_SECRET"),
    githubWebhookSecret: secret("GITHUB_WEBHOOK_SECRET"),
    admins: loginList(process.env.MODULO_ADMINS),
    trustedProxies: trustedFromEnv(), // throws on a bad entry, at startup
  };
  instance(); // throws at startup when APP_DOMAIN is missing in production
  return cached;
}
