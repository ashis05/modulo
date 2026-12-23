import { defineConfig } from "drizzle-kit";

// drizzle-kit is used only to *pull* (introspect) the schema that goose
// built. It never pushes or migrates: db/migrations is the source of truth.
// Output goes to src/server/db/generated and is never edited by hand.
export default defineConfig({
  dialect: "postgresql",
  out: "./src/server/db/generated",
  dbCredentials: {
    url: process.env.DATABASE_URL ?? "postgres://modulo:modulo@127.0.0.1:5432/modulo",
  },
  schemaFilter: ["public"],
  tablesFilter: ["!goose_db_version"],
  introspect: { casing: "camel" },
});
