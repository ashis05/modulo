import { drizzle } from "drizzle-orm/postgres-js";
import postgres from "postgres";
import { config } from "../config";
import * as relations from "./generated/relations";
import * as tables from "./generated/schema";

export const schema = { ...tables, ...relations };

function connect() {
  const client = postgres(config().databaseUrl, {
    max: 10,
    onnotice: () => {},
  });
  return drizzle(client, { schema });
}

export type DB = ReturnType<typeof connect>;
export type Tx = Parameters<Parameters<DB["transaction"]>[0]>[0];

let instance: DB | undefined;

export function db(): DB {
  instance ??= connect();
  return instance;
}

export * from "./generated/schema";
