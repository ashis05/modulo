#!/usr/bin/env bash
# Fixes drizzle-kit pull output that doesn't compile. Called by `make gen`.
set -euo pipefail
f="$(dirname "$0")/../src/server/db/generated/schema.ts"

# 1. bytea: drizzle-kit pull can't parse it. Define a Buffer column type.
sed -i '/TODO: failed to parse database type .bytea./d' "$f"
sed -i -E 's/\bunknown\("/bytea("/' "$f"
sed -i '1s/import { pgTable,/import { customType, pgTable,/' "$f"
if grep -q 'bytea("' "$f"; then
  sed -i '2a\
\
const bytea = customType<{ data: Buffer; driverData: Buffer }>({\
	dataType() {\
		return "bytea"\
	},\
})' "$f"
fi

# 2. apps.current_deployment_id -> deployments is a cycle (deployments.app_id ->
# apps), which makes TypeScript give up on both tables. The foreign key stays in
# the database (migration 00003); drizzle only needs it for types, and the
# relations in relations.ts still describe it.
perl -0pi -e 's/\tforeignKey\(\{\n\t\t\tcolumns: \[table\.currentDeploymentId\],\n\t\t\tforeignColumns: \[deployments\.id\],\n\t\t\tname: "apps_current_deployment_id_fkey"\n\t\t\}\)\.onDelete\("set null"\),\n//' "$f"

# 3. builds/deployments.change_request_id -> change_requests is a cycle too
# (change_requests.source_deployment_id -> deployments -> builds). The foreign
# keys stay in the database (migration 00017); drizzle only needs them for types.
for t in builds deployments; do
  perl -0pi -e 's/\tforeignKey\(\{\n\t\t\tcolumns: \[table\.changeRequestId\],\n\t\t\tforeignColumns: \[changeRequests\.id\],\n\t\t\tname: "'$t'_change_request_id_fkey"\n\t\t\}\)\.onDelete\("set null"\),\n//' "$f"
done
node "$(dirname "$0")/sort-generated.mjs" "${GEN_FKS:?GEN_FKS must point at the file written by gen-db.ts fks}"
node "$(dirname "$0")/dedupe-relations.mjs"

# 4. Migration 00020: release_runs -> change_requests -> release_snapshots ->
# release_runs, and release_runs <-> release_snapshots, are cycles. The foreign
# keys stay in the database; drizzle only needs them for types. This runs after
# sort-generated.mjs, which fixes the column order the patterns below match.
perl -0pi -e 's/\tforeignKey\(\{\n\t\t\tcolumns: \[table\.changeRequestId\],\n\t\t\tforeignColumns: \[changeRequests\.id\],\n\t\t\tname: "release_runs_change_request_id_fkey"\n\t\t\}\)\.onDelete\("set null"\),\n//' "$f"
perl -0pi -e 's/\tforeignKey\(\{\n\t\t\tcolumns: \[table\.snapshotId, table\.appId\],\n\t\t\tforeignColumns: \[releaseSnapshots\.id, releaseSnapshots\.appId\],\n\t\t\tname: "release_runs_snapshot_fk"\n\t\t\}\)\.onDelete\("set null"\),\n//' "$f"

# 5. drizzle-kit pull writes `.array().default([""])` for an array column whose
# database default is '{}'. Say what the database says. Every array column in
# this schema defaults to the empty array.
perl -pi -e 's/\.array\(\)\.default\(\[""\]\)/.array().default(sql`\x27{}\x27`)/g' "$f"
