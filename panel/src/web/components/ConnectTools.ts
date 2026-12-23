// What to type into each desktop tool. Pure data:
// no password is ever an input here. The one time a password is in a string is
// `connectionString`, called by the dialog while it shows the password once.

import type { DbKind } from "../lib/dbcredential";

export const LOCAL_HOST = "127.0.0.1";
export const PG_PORT = 15432;
export const REDIS_PORT = 16379;
export const defaultPort = (kind: DbKind) => (kind === "redis" ? REDIS_PORT : PG_PORT);

export type ToolCtx = {
  kind: DbKind;
  user: string; // ix_<12 hex>
  database: string;
  port: number;
};

// A row the user types into a tool. `saved` rows are the password: never a value.
export type ToolField = { label: string; value?: string; saved?: true };

export type ToolGuide = {
  id: string;
  name: string;
  // A command to paste into a terminal, or fields to type into a window.
  command?: string;
  intro: string;
  fields?: ToolField[];
  // Where to click, in plain words.
  steps?: string[];
};

const saved = (label = "Password"): ToolField => ({ label, saved: true });

// The string with no password: safe to show any time.
export function connectionUrl(c: ToolCtx): string {
  return c.kind === "redis"
    ? `redis://${c.user}@${LOCAL_HOST}:${c.port}`
    : `postgresql://${c.user}@${LOCAL_HOST}:${c.port}/${c.database}?sslmode=disable`;
}

// With the password, for the first-time display only. The password is
// base64url, so it needs no escaping in a URL.
export function connectionString(c: ToolCtx, password: string): string {
  return c.kind === "redis"
    ? `redis://${c.user}:${password}@${LOCAL_HOST}:${c.port}`
    : `postgresql://${c.user}:${password}@${LOCAL_HOST}:${c.port}/${c.database}?sslmode=disable`;
}

// The command that carries your tool's traffic to modulo.
export const tunnelCommand = (host: string, port: number) =>
  `cloudflared access tcp --hostname ${host} --url ${LOCAL_HOST}:${port}`;

// The tunnel is only worth starting once the window is really open. Not
// opened_at: a window that failed to open has it set too.
export const windowIsOpen = (
  w: { status: string; opened_at?: string | null } | null | undefined,
): boolean => w?.status === "open";

export function toolsFor(c: ToolCtx): ToolGuide[] {
  const hostPort: ToolField[] = [
    { label: "Host", value: LOCAL_HOST },
    { label: "Port", value: String(c.port) },
  ];
  if (c.kind === "redis") {
    return [
      {
        id: "redis-cli",
        name: "redis-cli",
        intro: "Run this in a second terminal. It asks for your password when it connects.",
        command: `redis-cli -h ${LOCAL_HOST} -p ${c.port} --user ${c.user} --askpass`,
      },
      {
        id: "redisinsight",
        name: "RedisInsight",
        intro: "Click Add Redis database, then Add database manually, and fill in:",
        fields: [
          ...hostPort,
          { label: "Username", value: c.user },
          saved(),
          { label: "Use TLS", value: "off" },
        ],
        steps: ["Leave Database Alias as you like. Press Add Redis Database."],
      },
      {
        id: "tableplus",
        name: "TablePlus",
        intro: "Click Create a new connection, choose Redis, press Create, and fill in:",
        fields: [
          ...hostPort,
          { label: "User", value: c.user },
          saved(),
          { label: "SSL", value: "off" },
        ],
        steps: ["Press Test. It should turn green. Then press Connect."],
      },
    ];
  }
  return [
    {
      id: "psql",
      name: "psql",
      intro: "Run this in a second terminal. It asks for your password when it connects.",
      command: `psql "${connectionUrl(c)}"`,
    },
    {
      id: "dbeaver",
      name: "DBeaver",
      intro: "Click New Database Connection, choose PostgreSQL, press Next, and fill in:",
      fields: [
        { label: "Connect by", value: "Host" },
        ...hostPort,
        { label: "Database", value: c.database },
        { label: "Username", value: c.user },
        saved(),
      ],
      steps: [
        "Leave the SSL tab as it is (SSL off). If you see a Driver properties tab, set sslmode to disable.",
        "Press Test Connection. If DBeaver offers to download the driver, say yes.",
      ],
    },
    {
      id: "datagrip",
      name: "DataGrip",
      intro: "Click + then Data Source, choose PostgreSQL, and fill in:",
      fields: [
        ...hostPort,
        { label: "User", value: c.user },
        saved("Password (Save: Forever)"),
        { label: "Database", value: c.database },
      ],
      steps: ["Open the Advanced tab and set sslmode to disable.", "Press Test Connection."],
    },
    {
      id: "tableplus",
      name: "TablePlus",
      intro: "Click Create a new connection, choose PostgreSQL, press Create, and fill in:",
      fields: [
        { label: "Name", value: c.database },
        ...hostPort,
        { label: "User", value: c.user },
        saved(),
        { label: "Database", value: c.database },
        { label: "SSL mode", value: "DISABLE" },
      ],
      steps: ["Press Test. It should turn green. Then press Connect."],
    },
    {
      id: "pgadmin",
      name: "pgAdmin",
      intro:
        "Right-click Servers, choose Register then Server. On General give it a name. On Connection fill in:",
      fields: [
        { label: "Host name/address", value: LOCAL_HOST },
        { label: "Port", value: String(c.port) },
        { label: "Maintenance database", value: c.database },
        { label: "Username", value: c.user },
        saved(),
      ],
      steps: ["Open the Parameters tab and set SSL mode to disable.", "Press Save."],
    },
  ];
}
