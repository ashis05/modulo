import { bigint, boolean, check, customType, foreignKey, index, integer, jsonb, numeric, pgSequence, pgTable, primaryKey, smallint, text, timestamp, type AnyPgColumn, unique, uniqueIndex, uuid } from "drizzle-orm/pg-core"
import { sql } from "drizzle-orm"

const bytea = customType<{ data: Buffer; driverData: Buffer }>({
	dataType() {
		return "bytea"
	},
})


export const accessRules = pgTable("access_rules", {
	id: uuid().default(sql`uuidv7()`).primaryKey().notNull(),
	kind: text().notNull(),
	matchType: text("match_type").notNull(),
	value: text().notNull(),
	note: text(),
	createdBy: uuid("created_by"),
	createdAt: timestamp("created_at", { withTimezone: true, mode: "date" }).defaultNow().notNull(),
	role: text().default('member').notNull(),
}, (table) => [
	foreignKey({
			columns: [table.createdBy],
			foreignColumns: [users.id],
			name: "access_rules_created_by_fkey"
		}).onDelete("set null"),
	unique("access_rules_kind_match_type_value_key").on(table.kind, table.matchType, table.value),
	check("access_rules_admin_role_check", sql`(role = 'member'::text) OR ((kind = 'allow'::text) AND (match_type = ANY (ARRAY['github_login'::text, 'email'::text])))`),
	check("access_rules_check", sql`(value = lower(value)) AND (value <> ''::text) AND (((match_type = 'github_login'::text) AND (value !~ '[@\s]'::text)) OR ((match_type = 'email'::text) AND (value ~ '^[^@\s]+@[^@\s]+$'::text)) OR ((match_type = 'email_domain'::text) AND (value ~ '^[^@\s]+\.[^@\s]+$'::text)))`),
	check("access_rules_kind_check", sql`kind = ANY (ARRAY['allow'::text, 'block'::text])`),
	check("access_rules_match_type_check", sql`match_type = ANY (ARRAY['github_login'::text, 'email'::text, 'email_domain'::text])`),
	check("access_rules_role_check", sql`role = ANY (ARRAY['admin'::text, 'member'::text])`),
]);

export const accounts = pgTable("accounts", {
	id: uuid().default(sql`uuidv7()`).primaryKey().notNull(),
	userId: uuid("user_id").notNull(),
	providerId: text("provider_id").notNull(),
	accountId: text("account_id").notNull(),
	accessToken: text("access_token"),
	refreshToken: text("refresh_token"),
	idToken: text("id_token"),
	accessTokenExpiresAt: timestamp("access_token_expires_at", { withTimezone: true, mode: "date" }),
	refreshTokenExpiresAt: timestamp("refresh_token_expires_at", { withTimezone: true, mode: "date" }),
	scope: text(),
	password: text(),
	createdAt: timestamp("created_at", { withTimezone: true, mode: "date" }).defaultNow().notNull(),
	updatedAt: timestamp("updated_at", { withTimezone: true, mode: "date" }).defaultNow().notNull(),
}, (table) => [
	index("accounts_user_id_idx").using("btree", table.userId.asc().nullsLast().op("uuid_ops")),
	foreignKey({
			columns: [table.userId],
			foreignColumns: [users.id],
			name: "accounts_user_id_fkey"
		}).onDelete("cascade"),
	unique("accounts_provider_id_account_id_key").on(table.accountId, table.providerId),
]);

export const agentHeartbeats = pgTable("agent_heartbeats", {
	agentId: text("agent_id").primaryKey().notNull(),
	version: text(),
	startedAt: timestamp("started_at", { withTimezone: true, mode: "date" }).defaultNow().notNull(),
	lastSeenAt: timestamp("last_seen_at", { withTimezone: true, mode: "date" }).defaultNow().notNull(),
	runningBuilds: integer("running_builds").default(0).notNull(),
});

export const appRuntimeEvents = pgTable("app_runtime_events", {
	// You can use { mode: "bigint" } if numbers are exceeding js number limitations
	id: bigint({ mode: "number" }).primaryKey().generatedAlwaysAsIdentity({ name: "app_runtime_events_id_seq", startWith: 1, increment: 1, minValue: 1, maxValue: 9223372036854775807, cache: 1 }),
	projectId: uuid("project_id").notNull(),
	appId: uuid("app_id"),
	databaseId: uuid("database_id"),
	deploymentId: uuid("deployment_id"),
	containerName: text("container_name").notNull(),
	kind: text().notNull(),
	exitCode: integer("exit_code"),
	oomKilled: boolean("oom_killed").default(false).notNull(),
	restartCount: integer("restart_count").default(0).notNull(),
	uptimeSeconds: integer("uptime_seconds"),
	occurredAt: timestamp("occurred_at", { withTimezone: true, mode: "date" }).notNull(),
	lastLines: text("last_lines"),
	createdAt: timestamp("created_at", { withTimezone: true, mode: "date" }).defaultNow().notNull(),
}, (table) => [
	index("app_runtime_events_age_idx").using("btree", table.occurredAt.asc().nullsLast().op("timestamptz_ops")),
	index("app_runtime_events_app_idx").using("btree", table.appId.asc().nullsLast().op("timestamptz_ops"), table.occurredAt.desc().nullsFirst().op("timestamptz_ops")).where(sql`(app_id IS NOT NULL)`),
	index("app_runtime_events_db_idx").using("btree", table.databaseId.asc().nullsLast().op("timestamptz_ops"), table.occurredAt.desc().nullsFirst().op("timestamptz_ops")).where(sql`(database_id IS NOT NULL)`),
	foreignKey({
			columns: [table.appId, table.projectId],
			foreignColumns: [apps.id, apps.projectId],
			name: "app_runtime_events_app_id_project_id_fkey"
		}).onDelete("cascade"),
	foreignKey({
			columns: [table.databaseId, table.projectId],
			foreignColumns: [databases.id, databases.projectId],
			name: "app_runtime_events_database_id_project_id_fkey"
		}).onDelete("cascade"),
	check("app_runtime_events_container_name_check", sql`length(container_name) <= 80`),
	check("app_runtime_events_kind_check", sql`kind = ANY (ARRAY['exit'::text, 'oom'::text, 'restart_loop'::text, 'missed'::text])`),
	check("app_runtime_events_last_lines_check", sql`octet_length(last_lines) <= 4096`),
	check("app_runtime_events_one_target", sql`(app_id IS NOT NULL) <> (database_id IS NOT NULL)`),
	check("app_runtime_events_restart_count_check", sql`restart_count >= 0`),
	check("app_runtime_events_uptime_seconds_check", sql`uptime_seconds >= 0`),
]);

export const apps = pgTable("apps", {
	id: uuid().default(sql`uuidv7()`).primaryKey().notNull(),
	projectId: uuid("project_id").notNull(),
	slug: text().notNull(),
	name: text().notNull(),
	// You can use { mode: "bigint" } if numbers are exceeding js number limitations
	repoId: bigint("repo_id", { mode: "number" }).notNull(),
	productionBranch: text("production_branch").notNull(),
	rootDir: text("root_dir").default('.').notNull(),
	port: integer().default(8080).notNull(),
	cpuMillis: integer("cpu_millis").default(500).notNull(),
	memoryMb: integer("memory_mb").default(256).notNull(),
	createdBy: uuid("created_by"),
	createdAt: timestamp("created_at", { withTimezone: true, mode: "date" }).defaultNow().notNull(),
	updatedAt: timestamp("updated_at", { withTimezone: true, mode: "date" }).defaultNow().notNull(),
	healthPath: text("health_path"),
	healthTimeoutSeconds: integer("health_timeout_seconds").default(60).notNull(),
	readOnlyRootfs: boolean("read_only_rootfs").default(true).notNull(),
	status: text().default('active').notNull(),
	currentDeploymentId: uuid("current_deployment_id"),
	redirectToPrimary: boolean("redirect_to_primary").default(true).notNull(),
	configSourceId: uuid("config_source_id"),
	managedFields: text("managed_fields").array().default(sql`'{}'`).notNull(),
	releaseCommand: text("release_command"),
	releaseTimeoutSeconds: integer("release_timeout_seconds").default(600).notNull(),
	rollbackCommand: text("rollback_command"),
}, (table) => [
	index("apps_config_source_idx").using("btree", table.configSourceId.asc().nullsLast().op("uuid_ops")).where(sql`(config_source_id IS NOT NULL)`),
	index("apps_project_idx").using("btree", table.projectId.asc().nullsLast().op("uuid_ops")),
	index("apps_repo_branch_idx").using("btree", table.repoId.asc().nullsLast().op("text_ops"), table.productionBranch.asc().nullsLast().op("int8_ops")),
	foreignKey({
			columns: [table.configSourceId, table.projectId, table.repoId],
			foreignColumns: [configSources.id, configSources.projectId, configSources.repoId],
			name: "apps_config_source_fk"
		}).onDelete("set null"),
	foreignKey({
			columns: [table.createdBy],
			foreignColumns: [users.id],
			name: "apps_created_by_fkey"
		}).onDelete("set null"),
	foreignKey({
			columns: [table.projectId],
			foreignColumns: [projects.id],
			name: "apps_project_id_fkey"
		}).onDelete("cascade"),
	foreignKey({
			columns: [table.repoId],
			foreignColumns: [githubRepos.repoId],
			name: "apps_repo_id_fkey"
		}).onDelete("restrict"),
	unique("apps_id_project_uk").on(table.id, table.projectId),
	unique("apps_slug_key").on(table.slug),
	check("apps_cpu_millis_check", sql`(cpu_millis >= 100) AND (cpu_millis <= 4000)`),
	check("apps_health_path_check", sql`(health_path IS NULL) OR ((health_path ~~ '/%'::text) AND (length(health_path) < 200))`),
	check("apps_health_timeout_seconds_check", sql`(health_timeout_seconds >= 10) AND (health_timeout_seconds <= 300)`),
	check("apps_managed_fields_known", sql`managed_fields <@ ARRAY['root'::text, 'port'::text, 'health'::text, 'health_timeout'::text, 'memory'::text, 'cpu'::text, 'read_only'::text, 'databases'::text, 'release'::text, 'release_timeout'::text, 'rollback'::text, 'crates'::text]`),
	check("apps_managed_needs_source", sql`(config_source_id IS NOT NULL) OR (managed_fields = '{}'::text[])`),
	check("apps_memory_mb_check", sql`(memory_mb >= 64) AND (memory_mb <= 4096)`),
	check("apps_name_check", sql`(length(btrim(name)) >= 1) AND (length(btrim(name)) <= 80)`),
	check("apps_port_check", sql`(port >= 1) AND (port <= 65535)`),
	check("apps_production_branch_check", sql`production_branch <> ''::text`),
	check("apps_release_command_ok", sql`(release_command IS NULL) OR (((char_length(release_command) >= 1) AND (char_length(release_command) <= 1024)) AND (release_command !~ '[\u0001-\u001f\u007f-\u009f]'::text) AND (release_command !~ '^\s*$'::text))`),
	check("apps_release_timeout_ok", sql`(release_timeout_seconds >= 30) AND (release_timeout_seconds <= 1800)`),
	check("apps_rollback_command_ok", sql`(rollback_command IS NULL) OR (((char_length(rollback_command) >= 1) AND (char_length(rollback_command) <= 1024)) AND (rollback_command !~ '[\u0001-\u001f\u007f-\u009f]'::text) AND (rollback_command !~ '^\s*$'::text))`),
	check("apps_root_dir_check", sql`(root_dir <> ''::text) AND (root_dir !~ '^/'::text) AND (root_dir !~ '(^|/)\.\.(/|$)'::text)`),
	check("apps_slug_check", sql`(slug ~ '^[a-z0-9]([a-z0-9-]*[a-z0-9])?$'::text) AND (length(slug) <= 40) AND (slug !~ '--'::text) AND (slug <> ALL (ARRAY['modulo'::text, 'edge'::text, 'www'::text, 'api'::text, 's3'::text]))`),
	check("apps_slug_not_gateway", sql`slug !~~ 'dbg-%'::text`),
	check("apps_status_check", sql`status = ANY (ARRAY['active'::text, 'deleting'::text])`),
]);

export const auditLog = pgTable("audit_log", {
	// You can use { mode: "bigint" } if numbers are exceeding js number limitations
	id: bigint({ mode: "number" }).primaryKey().generatedAlwaysAsIdentity({ name: "audit_log_id_seq", startWith: 1, increment: 1, minValue: 1, maxValue: 9223372036854775807, cache: 1 }),
	actorId: uuid("actor_id"),
	projectId: uuid("project_id"),
	action: text().notNull(),
	target: text(),
	metadata: jsonb().default({}).notNull(),
	ts: timestamp({ withTimezone: true, mode: "date" }).defaultNow().notNull(),
}, (table) => [
	index("audit_log_project_ts_idx").using("btree", table.projectId.asc().nullsLast().op("timestamptz_ops"), table.ts.desc().nullsFirst().op("timestamptz_ops")),
	index("audit_log_ts_idx").using("btree", table.ts.desc().nullsFirst().op("timestamptz_ops")),
	foreignKey({
			columns: [table.actorId],
			foreignColumns: [users.id],
			name: "audit_log_actor_id_fkey"
		}).onDelete("set null"),
	foreignKey({
			columns: [table.projectId],
			foreignColumns: [projects.id],
			name: "audit_log_project_id_fkey"
		}).onDelete("set null"),
]);

export const backups = pgTable("backups", {
	id: uuid().default(sql`uuidv7()`).primaryKey().notNull(),
	projectId: uuid("project_id").notNull(),
	databaseId: uuid("database_id").notNull(),
	databaseSlug: text("database_slug").notNull(),
	databaseKind: text("database_kind").notNull(),
	engineVersion: text("engine_version"),
	kind: text().notNull(),
	status: text().default('queued').notNull(),
	objectKey: text("object_key"),
	// You can use { mode: "bigint" } if numbers are exceeding js number limitations
	sizeBytes: bigint("size_bytes", { mode: "number" }),
	sha256: bytea("sha256"),
	recipientFingerprint: text("recipient_fingerprint"),
	errorCode: text("error_code"),
	requestedBy: uuid("requested_by"),
	createdAt: timestamp("created_at", { withTimezone: true, mode: "date" }).defaultNow().notNull(),
	startedAt: timestamp("started_at", { withTimezone: true, mode: "date" }),
	finishedAt: timestamp("finished_at", { withTimezone: true, mode: "date" }),
	prunedAt: timestamp("pruned_at", { withTimezone: true, mode: "date" }),
}, (table) => [
	index("backups_database_idx").using("btree", table.databaseId.asc().nullsLast().op("text_ops"), table.kind.asc().nullsLast().op("uuid_ops"), table.createdAt.desc().nullsFirst().op("timestamptz_ops")),
	index("backups_project_idx").using("btree", table.projectId.asc().nullsLast().op("timestamptz_ops"), table.createdAt.desc().nullsFirst().op("timestamptz_ops")),
	uniqueIndex("backups_one_open_per_database").using("btree", table.databaseId.asc().nullsLast().op("uuid_ops")).where(sql`(status = ANY (ARRAY['queued'::text, 'running'::text]))`),
	foreignKey({
			columns: [table.projectId],
			foreignColumns: [projects.id],
			name: "backups_project_id_fkey"
		}).onDelete("cascade"),
	foreignKey({
			columns: [table.requestedBy],
			foreignColumns: [users.id],
			name: "backups_requested_by_fkey"
		}).onDelete("set null"),
	check("backups_database_kind_check", sql`database_kind = ANY (ARRAY['postgres'::text, 'redis'::text])`),
	check("backups_done_has_object", sql`(status <> 'done'::text) OR ((object_key IS NOT NULL) AND (size_bytes IS NOT NULL) AND (sha256 IS NOT NULL))`),
	check("backups_engine_version_check", sql`engine_version ~ '^[0-9]{1,2}$'::text`),
	check("backups_error_code_check", sql`error_code ~ '^[a-z_]{3,32}$'::text`),
	check("backups_kind_check", sql`kind = ANY (ARRAY['daily'::text, 'weekly'::text, 'final'::text, 'manual'::text])`),
	check("backups_object_key_check", sql`length(object_key) <= 1024`),
	check("backups_recipient_fingerprint_check", sql`recipient_fingerprint ~ '^[0-9a-f]{12}$'::text`),
	check("backups_sha256_check", sql`octet_length(sha256) = 32`),
	check("backups_size_bytes_check", sql`size_bytes >= 0`),
	check("backups_status_check", sql`status = ANY (ARRAY['queued'::text, 'running'::text, 'done'::text, 'failed'::text, 'pruned'::text])`),
]);

export const bucketLinks = pgTable("bucket_links", {
	id: uuid().default(sql`uuidv7()`).primaryKey().notNull(),
	bucketId: uuid("bucket_id").notNull(),
	appId: uuid("app_id").notNull(),
	projectId: uuid("project_id").notNull(),
	envPrefix: text("env_prefix").default('S3_').notNull(),
	status: text().default('pending').notNull(),
	garageKeyId: text("garage_key_id"),
	sealedSecret: bytea("sealed_secret"),
	keyId: text("key_id"),
	retiringKeyId: text("retiring_key_id"),
	rotatedAt: timestamp("rotated_at", { withTimezone: true, mode: "date" }),
	createdBy: uuid("created_by"),
	createdAt: timestamp("created_at", { withTimezone: true, mode: "date" }).defaultNow().notNull(),
	updatedAt: timestamp("updated_at", { withTimezone: true, mode: "date" }).defaultNow().notNull(),
}, (table) => [
	index("bucket_links_bucket_idx").using("btree", table.bucketId.asc().nullsLast().op("uuid_ops")),
	foreignKey({
			columns: [table.appId, table.projectId],
			foreignColumns: [apps.id, apps.projectId],
			name: "bucket_links_app_id_project_id_fkey"
		}).onDelete("cascade"),
	foreignKey({
			columns: [table.bucketId, table.projectId],
			foreignColumns: [buckets.id, buckets.projectId],
			name: "bucket_links_bucket_id_project_id_fkey"
		}).onDelete("cascade"),
	foreignKey({
			columns: [table.createdBy],
			foreignColumns: [users.id],
			name: "bucket_links_created_by_fkey"
		}).onDelete("set null"),
	unique("bucket_links_app_bucket_uk").on(table.appId, table.bucketId),
	unique("bucket_links_app_prefix_uk").on(table.appId, table.envPrefix),
	check("bucket_links_env_prefix_check", sql`(env_prefix ~ '^[A-Z][A-Z0-9_]{0,24}_$'::text) AND (env_prefix !~~ 'MODULO\_%'::text)`),
	check("bucket_links_ready_has_secrets", sql`(status <> 'ready'::text) OR ((garage_key_id IS NOT NULL) AND (sealed_secret IS NOT NULL) AND (key_id IS NOT NULL))`),
	check("bucket_links_status_check", sql`status = ANY (ARRAY['pending'::text, 'ready'::text, 'revoking'::text, 'failed'::text])`),
]);

export const buckets = pgTable("buckets", {
	id: uuid().default(sql`uuidv7()`).primaryKey().notNull(),
	projectId: uuid("project_id").notNull(),
	slug: text().notNull(),
	status: text().default('creating').notNull(),
	error: text(),
	s3Name: text("s3_name").generatedAlwaysAs(sql`((slug || '-'::text) || "right"(replace((id)::text, '-'::text, ''::text), 8))`),
	quotaMb: integer("quota_mb").default(5120).notNull(),
	maxObjects: integer("max_objects"),
	// You can use { mode: "bigint" } if numbers are exceeding js number limitations
	bytesUsed: bigint("bytes_used", { mode: "number" }),
	// You can use { mode: "bigint" } if numbers are exceeding js number limitations
	objectsUsed: bigint("objects_used", { mode: "number" }),
	// You can use { mode: "bigint" } if numbers are exceeding js number limitations
	unfinishedBytes: bigint("unfinished_bytes", { mode: "number" }),
	usageAt: timestamp("usage_at", { withTimezone: true, mode: "date" }),
	overQuota: boolean("over_quota").default(false).notNull(),
	sealedBrowseSecret: bytea("sealed_browse_secret"),
	keyId: text("key_id"),
	garageKeyId: text("garage_key_id"),
	createdVia: text("created_via").default('panel').notNull(),
	sourceAppId: uuid("source_app_id"),
	createdBy: uuid("created_by"),
	createdAt: timestamp("created_at", { withTimezone: true, mode: "date" }).defaultNow().notNull(),
	updatedAt: timestamp("updated_at", { withTimezone: true, mode: "date" }).defaultNow().notNull(),
}, (table) => [
	index("buckets_open_idx").using("btree", table.status.asc().nullsLast().op("text_ops")).where(sql`(status = ANY (ARRAY['creating'::text, 'deleting'::text]))`),
	index("buckets_project_idx").using("btree", table.projectId.asc().nullsLast().op("uuid_ops")),
	foreignKey({
			columns: [table.createdBy],
			foreignColumns: [users.id],
			name: "buckets_created_by_fkey"
		}).onDelete("set null"),
	foreignKey({
			columns: [table.projectId],
			foreignColumns: [projects.id],
			name: "buckets_project_id_fkey"
		}).onDelete("restrict"),
	foreignKey({
			columns: [table.sourceAppId],
			foreignColumns: [apps.id],
			name: "buckets_source_app_id_fkey"
		}).onDelete("set null"),
	unique("buckets_id_project_uk").on(table.id, table.projectId),
	unique("buckets_project_slug_uk").on(table.projectId, table.slug),
	unique("buckets_s3_name_uk").on(table.s3Name),
	check("buckets_bytes_used_check", sql`bytes_used >= 0`),
	check("buckets_created_via_check", sql`created_via = ANY (ARRAY['panel'::text, 'modulo_yml'::text])`),
	check("buckets_max_objects_check", sql`(max_objects >= 1) AND (max_objects <= 1000000)`),
	check("buckets_objects_used_check", sql`objects_used >= 0`),
	check("buckets_quota_mb_check", sql`(quota_mb >= 100) AND (quota_mb <= 10240)`),
	check("buckets_ready_has_secrets", sql`(status <> 'ready'::text) OR ((sealed_browse_secret IS NOT NULL) AND (key_id IS NOT NULL) AND (garage_key_id IS NOT NULL))`),
	check("buckets_slug_check", sql`(slug ~ '^[a-z]([a-z0-9-]{0,28}[a-z0-9])?$'::text) AND (slug !~ '--'::text) AND (slug !~~ 'modulo-%'::text)`),
	check("buckets_status_check", sql`status = ANY (ARRAY['creating'::text, 'ready'::text, 'error'::text, 'deleting'::text])`),
	check("buckets_unfinished_bytes_check", sql`unfinished_bytes >= 0`),
]);

export const buildLogLines = pgTable("build_log_lines", {
	buildId: uuid("build_id").notNull(),
	seq: integer().notNull(),
	ts: timestamp({ withTimezone: true, mode: "date" }).notNull(),
	line: text().notNull(),
}, (table) => [
	index("build_log_lines_ts_idx").using("btree", table.ts.asc().nullsLast().op("timestamptz_ops")),
	foreignKey({
			columns: [table.buildId],
			foreignColumns: [builds.id],
			name: "build_log_lines_build_id_fkey"
		}).onDelete("cascade"),
	primaryKey({ columns: [table.buildId, table.seq], name: "build_log_lines_pkey"}),
]);

export const builds = pgTable("builds", {
	id: uuid().default(sql`uuidv7()`).primaryKey().notNull(),
	appId: uuid("app_id").notNull(),
	commitSha: text("commit_sha"),
	commitMessage: text("commit_message"),
	trigger: text().notNull(),
	status: text().default('queued').notNull(),
	mode: text(),
	imageRef: text("image_ref"),
	error: text(),
	requestedBy: uuid("requested_by"),
	createdAt: timestamp("created_at", { withTimezone: true, mode: "date" }).defaultNow().notNull(),
	startedAt: timestamp("started_at", { withTimezone: true, mode: "date" }),
	finishedAt: timestamp("finished_at", { withTimezone: true, mode: "date" }),
	imagePrunedAt: timestamp("image_pruned_at", { withTimezone: true, mode: "date" }),
	changeRequestId: uuid("change_request_id"),
	cancelRequestedAt: timestamp("cancel_requested_at", { withTimezone: true, mode: "date" }),
	cancelRequestedBy: uuid("cancel_requested_by"),
}, (table) => [
	index("builds_app_created_idx").using("btree", table.appId.asc().nullsLast().op("timestamptz_ops"), table.createdAt.desc().nullsFirst().op("timestamptz_ops")),
	index("builds_change_request_idx").using("btree", table.changeRequestId.asc().nullsLast().op("uuid_ops")).where(sql`(change_request_id IS NOT NULL)`),
	foreignKey({
			columns: [table.appId],
			foreignColumns: [apps.id],
			name: "builds_app_id_fkey"
		}).onDelete("cascade"),
	foreignKey({
			columns: [table.cancelRequestedBy],
			foreignColumns: [users.id],
			name: "builds_cancel_requested_by_fkey"
		}).onDelete("set null"),
	foreignKey({
			columns: [table.requestedBy],
			foreignColumns: [users.id],
			name: "builds_requested_by_fkey"
		}).onDelete("set null"),
	check("builds_cancel_final", sql`(cancel_requested_at IS NULL) OR (status <> ALL (ARRAY['queued'::text, 'succeeded'::text]))`),
	check("builds_commit_sha_check", sql`commit_sha ~ '^[0-9a-f]{40}$'::text`),
	check("builds_mode_check", sql`mode = ANY (ARRAY['dockerfile'::text, 'railpack'::text])`),
	check("builds_status_check", sql`status = ANY (ARRAY['queued'::text, 'running'::text, 'succeeded'::text, 'failed'::text, 'cancelled'::text, 'timed_out'::text])`),
	check("builds_trigger_check", sql`trigger = ANY (ARRAY['push'::text, 'manual'::text])`),
]);

export const cfAccounts = pgTable("cf_accounts", {
	id: uuid().default(sql`uuidv7()`).primaryKey().notNull(),
	projectId: uuid("project_id").notNull(),
	name: text().notNull(),
	accountId: text("account_id").notNull(),
	sealedApiToken: bytea("sealed_api_token").notNull(),
	keyId: text("key_id").notNull(),
	status: text().default('connecting').notNull(),
	error: text(),
	tunnelId: text("tunnel_id"),
	tunnelName: text("tunnel_name"),
	connectorContainer: text("connector_container"),
	zones: jsonb().default([]).notNull(),
	createdBy: uuid("created_by"),
	createdAt: timestamp("created_at", { withTimezone: true, mode: "date" }).defaultNow().notNull(),
	updatedAt: timestamp("updated_at", { withTimezone: true, mode: "date" }).defaultNow().notNull(),
}, (table) => [
	index("cf_accounts_project_idx").using("btree", table.projectId.asc().nullsLast().op("uuid_ops")),
	foreignKey({
			columns: [table.createdBy],
			foreignColumns: [users.id],
			name: "cf_accounts_created_by_fkey"
		}).onDelete("set null"),
	foreignKey({
			columns: [table.projectId],
			foreignColumns: [projects.id],
			name: "cf_accounts_project_id_fkey"
		}).onDelete("cascade"),
	unique("cf_accounts_account_id_uk").on(table.accountId),
	unique("cf_accounts_id_project_uk").on(table.id, table.projectId),
	check("cf_accounts_account_id_check", sql`account_id ~ '^[0-9a-f]{32}$'::text`),
	check("cf_accounts_name_check", sql`(length(name) >= 1) AND (length(name) <= 100)`),
	check("cf_accounts_status_check", sql`status = ANY (ARRAY['connecting'::text, 'connected'::text, 'error'::text, 'disconnecting'::text])`),
]);

export const changeRequests = pgTable("change_requests", {
	id: uuid().default(sql`uuidv7()`).primaryKey().notNull(),
	projectId: uuid("project_id").notNull(),
	kind: text().notNull(),
	status: text().default('pending').notNull(),
	appId: uuid("app_id"),
	// You can use { mode: "bigint" } if numbers are exceeding js number limitations
	repoId: bigint("repo_id", { mode: "number" }),
	branch: text(),
	configSourceId: uuid("config_source_id"),
	commitSha: text("commit_sha"),
	commitMessage: text("commit_message"),
	sourceDeploymentId: uuid("source_deployment_id"),
	requestedBy: uuid("requested_by"),
	// You can use { mode: "bigint" } if numbers are exceeding js number limitations
	pusherGithubId: bigint("pusher_github_id", { mode: "number" }),
	pusherLogin: text("pusher_login"),
	plan: jsonb().default([]).notNull(),
	planHash: text("plan_hash").notNull(),
	decidedBy: uuid("decided_by"),
	decidedAt: timestamp("decided_at", { withTimezone: true, mode: "date" }),
	decisionInput: jsonb("decision_input").default({}).notNull(),
	error: text(),
	createdAt: timestamp("created_at", { withTimezone: true, mode: "date" }).defaultNow().notNull(),
	updatedAt: timestamp("updated_at", { withTimezone: true, mode: "date" }).defaultNow().notNull(),
	releaseSnapshotId: uuid("release_snapshot_id"),
}, (table) => [
	index("change_requests_app_idx").using("btree", table.appId.asc().nullsLast().op("uuid_ops")).where(sql`(app_id IS NOT NULL)`),
	index("change_requests_deployment_idx").using("btree", table.sourceDeploymentId.asc().nullsLast().op("uuid_ops")).where(sql`(source_deployment_id IS NOT NULL)`),
	index("change_requests_project_status_idx").using("btree", table.projectId.asc().nullsLast().op("timestamptz_ops"), table.status.asc().nullsLast().op("uuid_ops"), table.createdAt.asc().nullsLast().op("uuid_ops")),
	index("change_requests_snapshot_idx").using("btree", table.releaseSnapshotId.asc().nullsLast().op("uuid_ops")).where(sql`(release_snapshot_id IS NOT NULL)`),
	index("change_requests_source_idx").using("btree", table.configSourceId.asc().nullsLast().op("uuid_ops")).where(sql`(config_source_id IS NOT NULL)`),
	uniqueIndex("change_requests_one_pending_push").using("btree", table.projectId.asc().nullsLast().op("int8_ops"), table.repoId.asc().nullsLast().op("int8_ops"), table.branch.asc().nullsLast().op("int8_ops")).where(sql`((kind = 'push'::text) AND (status = 'pending'::text))`),
	uniqueIndex("change_requests_one_pending_release").using("btree", table.appId.asc().nullsLast().op("uuid_ops"), table.kind.asc().nullsLast().op("uuid_ops")).where(sql`((kind = ANY (ARRAY['release_rollback'::text, 'release_restore'::text])) AND (status = 'pending'::text))`),
	foreignKey({
			columns: [table.appId, table.projectId],
			foreignColumns: [apps.id, apps.projectId],
			name: "change_requests_app_id_project_id_fkey"
		}).onDelete("cascade"),
	foreignKey({
			columns: [table.configSourceId, table.projectId, table.repoId],
			foreignColumns: [configSources.id, configSources.projectId, configSources.repoId],
			name: "change_requests_config_source_id_project_id_repo_id_fkey"
		}).onDelete("set null"),
	foreignKey({
			columns: [table.decidedBy],
			foreignColumns: [users.id],
			name: "change_requests_decided_by_fkey"
		}).onDelete("set null"),
	foreignKey({
			columns: [table.projectId],
			foreignColumns: [projects.id],
			name: "change_requests_project_id_fkey"
		}).onDelete("cascade"),
	foreignKey({
			columns: [table.releaseSnapshotId, table.appId],
			foreignColumns: [releaseSnapshots.id, releaseSnapshots.appId],
			name: "change_requests_release_snapshot_id_app_id_fkey"
		}).onDelete("set null"),
	foreignKey({
			columns: [table.repoId],
			foreignColumns: [githubRepos.repoId],
			name: "change_requests_repo_id_fkey"
		}).onDelete("cascade"),
	foreignKey({
			columns: [table.requestedBy],
			foreignColumns: [users.id],
			name: "change_requests_requested_by_fkey"
		}).onDelete("set null"),
	foreignKey({
			columns: [table.sourceDeploymentId, table.appId],
			foreignColumns: [deployments.id, deployments.appId],
			name: "change_requests_source_deployment_id_app_id_fkey"
		}).onDelete("set null"),
	check("change_requests_branch_check", sql`(branch IS NULL) OR ((branch <> ''::text) AND (length(branch) <= 255))`),
	check("change_requests_commit_sha_check", sql`commit_sha ~ '^[0-9a-f]{40}$'::text`),
	check("change_requests_decided_at", sql`(status <> ALL (ARRAY['applying'::text, 'applied'::text, 'rejected'::text])) OR (decided_at IS NOT NULL)`),
	check("change_requests_decision_input_check", sql`jsonb_typeof(decision_input) = 'object'::text`),
	check("change_requests_kind_app", sql`(kind = 'push'::text) OR ((app_id IS NOT NULL) AND (repo_id IS NULL) AND (branch IS NULL) AND (config_source_id IS NULL) AND (pusher_github_id IS NULL) AND (pusher_login IS NULL))`),
	check("change_requests_kind_check", sql`kind = ANY (ARRAY['push'::text, 'build'::text, 'redeploy'::text, 'rollback'::text, 'release_rollback'::text, 'release_restore'::text])`),
	check("change_requests_kind_push", sql`(kind <> 'push'::text) OR ((app_id IS NULL) AND (repo_id IS NOT NULL) AND (branch IS NOT NULL) AND (commit_sha IS NOT NULL) AND (source_deployment_id IS NULL))`),
	check("change_requests_kind_redeploy", sql`(kind <> ALL (ARRAY['redeploy'::text, 'rollback'::text])) OR (source_deployment_id IS NOT NULL) OR (status <> ALL (ARRAY['pending'::text, 'applying'::text]))`),
	check("change_requests_kind_release", sql`((kind = 'release_restore'::text) OR (release_snapshot_id IS NULL)) AND ((kind <> 'release_restore'::text) OR (release_snapshot_id IS NOT NULL) OR (status <> ALL (ARRAY['pending'::text, 'applying'::text]))) AND ((kind <> ALL (ARRAY['release_rollback'::text, 'release_restore'::text])) OR (source_deployment_id IS NULL))`),
	check("change_requests_kind_source", sql`(kind <> ALL (ARRAY['build'::text, 'push'::text])) OR (source_deployment_id IS NULL)`),
	check("change_requests_pending_undecided", sql`(status <> 'pending'::text) OR (decided_at IS NULL)`),
	check("change_requests_plan_check", sql`(jsonb_typeof(plan) = 'array'::text) AND (jsonb_array_length(plan) <= 256)`),
	check("change_requests_plan_hash_check", sql`plan_hash ~ '^[0-9a-f]{64}$'::text`),
	check("change_requests_pusher_login_check", sql`(pusher_login IS NULL) OR (length(pusher_login) <= 100)`),
	check("change_requests_status_check", sql`status = ANY (ARRAY['pending'::text, 'applying'::text, 'applied'::text, 'rejected'::text, 'superseded'::text, 'failed'::text])`),
]);

export const configSources = pgTable("config_sources", {
	id: uuid().default(sql`uuidv7()`).primaryKey().notNull(),
	projectId: uuid("project_id").notNull(),
	// You can use { mode: "bigint" } if numbers are exceeding js number limitations
	repoId: bigint("repo_id", { mode: "number" }).notNull(),
	branch: text().notNull(),
	lastCommitSha: text("last_commit_sha"),
	lastSyncedAt: timestamp("last_synced_at", { withTimezone: true, mode: "date" }),
	status: text().default('waiting').notNull(),
	problems: jsonb().default([]).notNull(),
	connectedBy: uuid("connected_by"),
	createdAt: timestamp("created_at", { withTimezone: true, mode: "date" }).defaultNow().notNull(),
	updatedAt: timestamp("updated_at", { withTimezone: true, mode: "date" }).defaultNow().notNull(),
}, (table) => [
	index("config_sources_project_idx").using("btree", table.projectId.asc().nullsLast().op("uuid_ops")),
	foreignKey({
			columns: [table.connectedBy],
			foreignColumns: [users.id],
			name: "config_sources_connected_by_fkey"
		}).onDelete("set null"),
	foreignKey({
			columns: [table.projectId],
			foreignColumns: [projects.id],
			name: "config_sources_project_id_fkey"
		}).onDelete("cascade"),
	foreignKey({
			columns: [table.repoId],
			foreignColumns: [githubRepos.repoId],
			name: "config_sources_repo_id_fkey"
		}).onDelete("cascade"),
	unique("config_sources_id_project_repo_uk").on(table.id, table.projectId, table.repoId),
	unique("config_sources_id_project_uk").on(table.id, table.projectId),
	unique("config_sources_repo_uk").on(table.repoId),
	check("config_sources_branch_check", sql`(branch <> ''::text) AND (length(branch) <= 255)`),
	check("config_sources_last_commit_sha_check", sql`last_commit_sha ~ '^[0-9a-f]{40}$'::text`),
	check("config_sources_problems_check", sql`(jsonb_typeof(problems) = 'array'::text) AND (jsonb_array_length(problems) <= 20)`),
	check("config_sources_status_check", sql`status = ANY (ARRAY['waiting'::text, 'ok'::text, 'invalid'::text, 'missing'::text])`),
]);

export const crateRequests = pgTable("crate_requests", {
	id: uuid().default(sql`uuidv7()`).primaryKey().notNull(),
	projectId: uuid("project_id").notNull(),
	bucketId: uuid("bucket_id").notNull(),
	userId: uuid("user_id"),
	op: text().notNull(),
	mode: text().notNull(),
	status: text().default('queued').notNull(),
	cancelRequested: boolean("cancel_requested").default(false).notNull(),
	sealedInput: bytea("sealed_input"),
	keyId: text("key_id"),
	createdAt: timestamp("created_at", { withTimezone: true, mode: "date" }).defaultNow().notNull(),
	startedAt: timestamp("started_at", { withTimezone: true, mode: "date" }),
	finishedAt: timestamp("finished_at", { withTimezone: true, mode: "date" }),
	errorCode: text("error_code"),
	rowCount: integer("row_count"),
	// You can use { mode: "bigint" } if numbers are exceeding js number limitations
	bytes: bigint({ mode: "number" }),
	ms: integer(),
}, (table) => [
	index("crate_requests_created_idx").using("btree", table.createdAt.asc().nullsLast().op("timestamptz_ops")),
	index("crate_requests_user_open_idx").using("btree", table.userId.asc().nullsLast().op("uuid_ops")).where(sql`(status = ANY (ARRAY['queued'::text, 'running'::text]))`),
	foreignKey({
			columns: [table.bucketId, table.projectId],
			foreignColumns: [buckets.id, buckets.projectId],
			name: "crate_requests_bucket_id_project_id_fkey"
		}).onDelete("cascade"),
	foreignKey({
			columns: [table.userId],
			foreignColumns: [users.id],
			name: "crate_requests_user_id_fkey"
		}).onDelete("set null"),
	check("crate_requests_error_code_check", sql`error_code ~ '^[a-z_]{3,24}$'::text`),
	check("crate_requests_mode_check", sql`mode = ANY (ARRAY['read'::text, 'write'::text])`),
	check("crate_requests_mode_matches_op", sql`(mode = 'write'::text) = (op = ANY (ARRAY['mkdir'::text, 'delete'::text, 'upload'::text, 'upload_part'::text, 'upload_begin'::text, 'upload_complete'::text, 'upload_abort'::text]))`),
	check("crate_requests_op_check", sql`op = ANY (ARRAY['list'::text, 'head'::text, 'search'::text, 'mkdir'::text, 'delete'::text, 'download'::text, 'preview'::text, 'upload'::text, 'upload_part'::text, 'upload_begin'::text, 'upload_complete'::text, 'upload_abort'::text])`),
	check("crate_requests_status_check", sql`status = ANY (ARRAY['queued'::text, 'running'::text, 'done'::text, 'failed'::text, 'cancelled'::text, 'refused'::text])`),
]);

export const crateResults = pgTable("crate_results", {
	requestId: uuid("request_id").primaryKey().notNull(),
	sealedBody: bytea("sealed_body").notNull(),
	expiresAt: timestamp("expires_at", { withTimezone: true, mode: "date" }).notNull(),
}, (table) => [
	index("crate_results_expiry_idx").using("btree", table.expiresAt.asc().nullsLast().op("timestamptz_ops")),
	foreignKey({
			columns: [table.requestId],
			foreignColumns: [crateRequests.id],
			name: "crate_results_request_id_fkey"
		}).onDelete("cascade"),
]);

export const databaseLinks = pgTable("database_links", {
	id: uuid().default(sql`uuidv7()`).primaryKey().notNull(),
	databaseId: uuid("database_id").notNull(),
	appId: uuid("app_id").notNull(),
	projectId: uuid("project_id").notNull(),
	envKey: text("env_key").notNull(),
	createdBy: uuid("created_by"),
	createdAt: timestamp("created_at", { withTimezone: true, mode: "date" }).defaultNow().notNull(),
	updatedAt: timestamp("updated_at", { withTimezone: true, mode: "date" }).defaultNow().notNull(),
	configSourceId: uuid("config_source_id"),
}, (table) => [
	index("database_links_config_source_idx").using("btree", table.configSourceId.asc().nullsLast().op("uuid_ops")).where(sql`(config_source_id IS NOT NULL)`),
	index("database_links_db_idx").using("btree", table.databaseId.asc().nullsLast().op("uuid_ops")),
	foreignKey({
			columns: [table.appId, table.projectId],
			foreignColumns: [apps.id, apps.projectId],
			name: "database_links_app_id_project_id_fkey"
		}).onDelete("cascade"),
	foreignKey({
			columns: [table.configSourceId, table.projectId],
			foreignColumns: [configSources.id, configSources.projectId],
			name: "database_links_config_source_fk"
		}).onDelete("set null"),
	foreignKey({
			columns: [table.createdBy],
			foreignColumns: [users.id],
			name: "database_links_created_by_fkey"
		}).onDelete("set null"),
	foreignKey({
			columns: [table.databaseId, table.projectId],
			foreignColumns: [databases.id, databases.projectId],
			name: "database_links_database_id_project_id_fkey"
		}).onDelete("cascade"),
	unique("database_links_app_db_uk").on(table.appId, table.databaseId),
	unique("database_links_app_key_uk").on(table.appId, table.envKey),
	check("database_links_env_key_check", sql`(env_key ~ '^[A-Za-z_][A-Za-z0-9_]*$'::text) AND (length(env_key) <= 128) AND (env_key !~~ 'MODULO\_%'::text) AND (env_key <> ALL (ARRAY['PORT'::text, 'HOSTNAME'::text]))`),
]);

export const databases = pgTable("databases", {
	id: uuid().default(sql`uuidv7()`).primaryKey().notNull(),
	projectId: uuid("project_id").notNull(),
	slug: text().notNull(),
	kind: text().notNull(),
	version: text().notNull(),
	status: text().default('creating').notNull(),
	health: text(),
	healthAt: timestamp("health_at", { withTimezone: true, mode: "date" }),
	error: text(),
	imageRef: text("image_ref"),
	sealedPassword: bytea("sealed_password"),
	sealedRoPassword: bytea("sealed_ro_password"),
	sealedRwPassword: bytea("sealed_rw_password"),
	sealedAdminPassword: bytea("sealed_admin_password"),
	keyId: text("key_id"),
	memoryMb: integer("memory_mb").notNull(),
	cpuMillis: integer("cpu_millis").notNull(),
	diskQuotaMb: integer("disk_quota_mb").notNull(),
	// You can use { mode: "bigint" } if numbers are exceeding js number limitations
	volumeBytes: bigint("volume_bytes", { mode: "number" }),
	volumeAt: timestamp("volume_at", { withTimezone: true, mode: "date" }),
	overQuota: boolean("over_quota").default(false).notNull(),
	readOnlyGuard: boolean("read_only_guard").default(false).notNull(),
	createdVia: text("created_via").default('panel').notNull(),
	sourceAppId: uuid("source_app_id"),
	createdBy: uuid("created_by"),
	createdAt: timestamp("created_at", { withTimezone: true, mode: "date" }).defaultNow().notNull(),
	updatedAt: timestamp("updated_at", { withTimezone: true, mode: "date" }).defaultNow().notNull(),
	gatewayLabel: text("gateway_label").default(sql`(\'dbg-\'::text || "left"(replace((gen_random_uuid())::text, \'-\'::text, \'::text), 10))`).notNull(),
	deleteBlockedCode: text("delete_blocked_code"),
	containerName: text("container_name"),
	volumeName: text("volume_name"),
	rolePrefix: text("role_prefix").default('modulo').notNull(),
}, (table) => [
	index("databases_open_idx").using("btree", table.status.asc().nullsLast().op("text_ops")).where(sql`(status = ANY (ARRAY['creating'::text, 'restarting'::text, 'deleting'::text]))`),
	index("databases_project_idx").using("btree", table.projectId.asc().nullsLast().op("uuid_ops")),
	foreignKey({
			columns: [table.createdBy],
			foreignColumns: [users.id],
			name: "databases_created_by_fkey"
		}).onDelete("set null"),
	foreignKey({
			columns: [table.projectId],
			foreignColumns: [projects.id],
			name: "databases_project_id_fkey"
		}).onDelete("restrict"),
	foreignKey({
			columns: [table.sourceAppId],
			foreignColumns: [apps.id],
			name: "databases_source_app_id_fkey"
		}).onDelete("set null"),
	unique("databases_container_uk").on(table.containerName),
	unique("databases_gateway_label_uk").on(table.gatewayLabel),
	unique("databases_id_project_uk").on(table.id, table.projectId),
	unique("databases_project_slug_uk").on(table.projectId, table.slug),
	unique("databases_volume_uk").on(table.volumeName),
	check("databases_container_name_check", sql`container_name ~ '^[a-z][a-z0-9]{0,15}-db-[0-9a-f]{8}$'::text`),
	check("databases_cpu_millis_check", sql`(cpu_millis >= 100) AND (cpu_millis <= 2000)`),
	check("databases_created_via_check", sql`created_via = ANY (ARRAY['panel'::text, 'modulo_yml'::text])`),
	check("databases_delete_blocked_code_check", sql`delete_blocked_code ~ '^[a-z_]{3,32}$'::text`),
	check("databases_disk_quota_mb_check", sql`(disk_quota_mb >= 128) AND (disk_quota_mb <= 10240)`),
	check("databases_gateway_label_fmt", sql`gateway_label ~ '^dbg-[0-9a-f]{10}$'::text`),
	check("databases_health_check", sql`health = ANY (ARRAY['healthy'::text, 'unhealthy'::text, 'starting'::text, 'stopped'::text, 'missing'::text])`),
	check("databases_kind_check", sql`kind = ANY (ARRAY['postgres'::text, 'redis'::text])`),
	check("databases_live_has_secrets", sql`(status <> ALL (ARRAY['ready'::text, 'restarting'::text])) OR ((sealed_password IS NOT NULL) AND (sealed_ro_password IS NOT NULL) AND (sealed_rw_password IS NOT NULL) AND (key_id IS NOT NULL) AND (image_ref IS NOT NULL) AND ((kind = 'postgres'::text) OR (sealed_admin_password IS NOT NULL)))`),
	check("databases_memory_mb_check", sql`(memory_mb >= 64) AND (memory_mb <= 2048)`),
	check("databases_role_prefix_check", sql`role_prefix ~ '^[a-z][a-z0-9]{0,15}$'::text`),
	check("databases_slug_check", sql`(slug ~ '^[a-z]([a-z0-9-]{0,28}[a-z0-9])?$'::text) AND (slug !~ '--'::text) AND (slug !~~ 'modulo-%'::text)`),
	check("databases_status_check", sql`status = ANY (ARRAY['creating'::text, 'ready'::text, 'restarting'::text, 'error'::text, 'deleting'::text, 'renaming'::text])`),
	check("databases_version_check", sql`version ~ '^[0-9]{1,2}$'::text`),
	check("databases_volume_bytes_check", sql`volume_bytes >= 0`),
	check("databases_volume_name_check", sql`volume_name ~ '^[a-z][a-z0-9]{0,15}-dbdata-[0-9a-f]{8}$'::text`),
]);

export const dbAccessWindows = pgTable("db_access_windows", {
	id: uuid().default(sql`uuidv7()`).primaryKey().notNull(),
	loginId: uuid("login_id").notNull(),
	databaseId: uuid("database_id").notNull(),
	status: text().default('requested').notNull(),
	createdAt: timestamp("created_at", { withTimezone: true, mode: "date" }).defaultNow().notNull(),
	expiresAt: timestamp("expires_at", { withTimezone: true, mode: "date" }).notNull(),
	openedAt: timestamp("opened_at", { withTimezone: true, mode: "date" }),
	closedAt: timestamp("closed_at", { withTimezone: true, mode: "date" }),
	closedReason: text("closed_reason"),
	closedBy: uuid("closed_by"),
	error: text(),
}, (table) => [
	index("db_access_windows_expiry_idx").using("btree", table.expiresAt.asc().nullsLast().op("timestamptz_ops")).where(sql`(status = ANY (ARRAY['requested'::text, 'open'::text]))`),
	uniqueIndex("db_access_windows_live_uk").using("btree", table.loginId.asc().nullsLast().op("uuid_ops")).where(sql`(status = ANY (ARRAY['requested'::text, 'open'::text]))`),
	foreignKey({
			columns: [table.closedBy],
			foreignColumns: [users.id],
			name: "db_access_windows_closed_by_fkey"
		}).onDelete("set null"),
	foreignKey({
			columns: [table.loginId, table.databaseId],
			foreignColumns: [dbLogins.id, dbLogins.databaseId],
			name: "db_access_windows_login_id_database_id_fkey"
		}).onDelete("cascade"),
	check("db_access_windows_closed_reason_check", sql`closed_reason = ANY (ARRAY['user'::text, 'admin'::text, 'expired'::text, 'role_lost'::text, 'blocked'::text, 'db_deleted'::text, 'replaced'::text])`),
	check("db_access_windows_max_24h", sql`(expires_at > created_at) AND (expires_at <= (created_at + '24:00:00'::interval))`),
	check("db_access_windows_status_check", sql`status = ANY (ARRAY['requested'::text, 'open'::text, 'failed'::text, 'closed'::text])`),
]);

export const dbDumpChunks = pgTable("db_dump_chunks", {
	dumpId: uuid("dump_id").notNull(),
	seq: integer().notNull(),
	sealedBody: bytea("sealed_body").notNull(),
}, (table) => [
	foreignKey({
			columns: [table.dumpId],
			foreignColumns: [dbDumps.id],
			name: "db_dump_chunks_dump_id_fkey"
		}).onDelete("cascade"),
	primaryKey({ columns: [table.dumpId, table.seq], name: "db_dump_chunks_pkey"}),
	check("db_dump_chunks_seq_check", sql`seq >= 0`),
]);

export const dbDumps = pgTable("db_dumps", {
	id: uuid().default(sql`uuidv7()`).primaryKey().notNull(),
	projectId: uuid("project_id").notNull(),
	databaseId: uuid("database_id").notNull(),
	userId: uuid("user_id"),
	status: text().default('queued').notNull(),
	sealedInput: bytea("sealed_input"),
	keyId: text("key_id"),
	tokenHash: bytea("token_hash"),
	expiresAt: timestamp("expires_at", { withTimezone: true, mode: "date" }),
	chunkCount: integer("chunk_count"),
	// You can use { mode: "bigint" } if numbers are exceeding js number limitations
	bytes: bigint({ mode: "number" }),
	errorCode: text("error_code"),
	createdAt: timestamp("created_at", { withTimezone: true, mode: "date" }).defaultNow().notNull(),
	startedAt: timestamp("started_at", { withTimezone: true, mode: "date" }),
	finishedAt: timestamp("finished_at", { withTimezone: true, mode: "date" }),
	downloadedAt: timestamp("downloaded_at", { withTimezone: true, mode: "date" }),
}, (table) => [
	index("db_dumps_expiry_idx").using("btree", table.expiresAt.asc().nullsLast().op("timestamptz_ops")).where(sql`(status = ANY (ARRAY['ready'::text, 'downloading'::text]))`),
	index("db_dumps_project_idx").using("btree", table.projectId.asc().nullsLast().op("timestamptz_ops"), table.createdAt.desc().nullsFirst().op("timestamptz_ops")),
	index("db_dumps_user_idx").using("btree", table.userId.asc().nullsLast().op("uuid_ops"), table.createdAt.desc().nullsFirst().op("timestamptz_ops")),
	uniqueIndex("db_dumps_one_open_per_database").using("btree", table.databaseId.asc().nullsLast().op("uuid_ops")).where(sql`(status = ANY (ARRAY['queued'::text, 'running'::text, 'ready'::text, 'downloading'::text]))`),
	foreignKey({
			columns: [table.databaseId, table.projectId],
			foreignColumns: [databases.id, databases.projectId],
			name: "db_dumps_database_id_project_id_fkey"
		}).onDelete("cascade"),
	foreignKey({
			columns: [table.userId],
			foreignColumns: [users.id],
			name: "db_dumps_user_id_fkey"
		}).onDelete("set null"),
	check("db_dumps_bytes_check", sql`bytes >= 0`),
	check("db_dumps_chunk_count_check", sql`chunk_count >= 0`),
	check("db_dumps_error_code_check", sql`error_code ~ '^[a-z_]{3,32}$'::text`),
	check("db_dumps_key_id_check", sql`(length(key_id) >= 1) AND (length(key_id) <= 64)`),
	check("db_dumps_no_input_when_finished", sql`(status = ANY (ARRAY['queued'::text, 'running'::text])) OR (sealed_input IS NULL)`),
	check("db_dumps_sealed_input_check", sql`octet_length(sealed_input) <= 4096`),
	check("db_dumps_status_check", sql`status = ANY (ARRAY['queued'::text, 'running'::text, 'ready'::text, 'downloading'::text, 'done'::text, 'failed'::text, 'expired'::text])`),
	check("db_dumps_token_hash_check", sql`octet_length(token_hash) = 32`),
]);

export const dbLogins = pgTable("db_logins", {
	id: uuid().default(sql`uuidv7()`).primaryKey().notNull(),
	databaseId: uuid("database_id").notNull(),
	projectId: uuid("project_id").notNull(),
	userId: uuid("user_id").notNull(),
	access: text().notNull(),
	roleName: text("role_name").notNull(),
	status: text().default('pending').notNull(),
	sealedVerifier: bytea("sealed_verifier"),
	keyId: text("key_id"),
	error: text(),
	createdAt: timestamp("created_at", { withTimezone: true, mode: "date" }).defaultNow().notNull(),
	passwordChangedAt: timestamp("password_changed_at", { withTimezone: true, mode: "date" }).defaultNow().notNull(),
	revokedAt: timestamp("revoked_at", { withTimezone: true, mode: "date" }),
	revokedReason: text("revoked_reason"),
	revokedBy: uuid("revoked_by"),
}, (table) => [
	uniqueIndex("db_logins_live_uk").using("btree", table.databaseId.asc().nullsLast().op("uuid_ops"), table.userId.asc().nullsLast().op("uuid_ops")).where(sql`(status <> 'revoked'::text)`),
	foreignKey({
			columns: [table.databaseId, table.projectId],
			foreignColumns: [databases.id, databases.projectId],
			name: "db_logins_database_id_project_id_fkey"
		}).onDelete("cascade"),
	foreignKey({
			columns: [table.revokedBy],
			foreignColumns: [users.id],
			name: "db_logins_revoked_by_fkey"
		}).onDelete("set null"),
	foreignKey({
			columns: [table.userId],
			foreignColumns: [users.id],
			name: "db_logins_user_id_fkey"
		}).onDelete("cascade"),
	unique("db_logins_id_db_uk").on(table.databaseId, table.id),
	check("db_logins_access_check", sql`access = ANY (ARRAY['read'::text, 'write'::text])`),
	check("db_logins_revoked_reason_check", sql`revoked_reason = ANY (ARRAY['user'::text, 'admin'::text, 'role_lost'::text, 'blocked'::text, 'db_deleted'::text, 'orphan_sweep'::text])`),
	check("db_logins_role_name_check", sql`role_name ~ '^ix_[0-9a-f]{12}$'::text`),
	check("db_logins_status_check", sql`status = ANY (ARRAY['pending'::text, 'ready'::text, 'failed'::text, 'revoked'::text])`),
	check("db_logins_verifier", sql`((status = 'revoked'::text) AND (sealed_verifier IS NULL)) OR ((status <> 'revoked'::text) AND (sealed_verifier IS NOT NULL))`),
]);

export const dbRequests = pgTable("db_requests", {
	id: uuid().default(sql`uuidv7()`).primaryKey().notNull(),
	projectId: uuid("project_id").notNull(),
	databaseId: uuid("database_id").notNull(),
	userId: uuid("user_id"),
	op: text().notNull(),
	mode: text().notNull(),
	status: text().default('queued').notNull(),
	cancelRequested: boolean("cancel_requested").default(false).notNull(),
	sealedInput: bytea("sealed_input"),
	keyId: text("key_id"),
	createdAt: timestamp("created_at", { withTimezone: true, mode: "date" }).defaultNow().notNull(),
	startedAt: timestamp("started_at", { withTimezone: true, mode: "date" }),
	finishedAt: timestamp("finished_at", { withTimezone: true, mode: "date" }),
	errorCode: text("error_code"),
	rowCount: integer("row_count"),
	bytes: integer(),
	ms: integer(),
}, (table) => [
	index("db_requests_created_idx").using("btree", table.createdAt.asc().nullsLast().op("timestamptz_ops")),
	index("db_requests_user_open_idx").using("btree", table.userId.asc().nullsLast().op("uuid_ops")).where(sql`(status = ANY (ARRAY['queued'::text, 'running'::text]))`),
	foreignKey({
			columns: [table.databaseId, table.projectId],
			foreignColumns: [databases.id, databases.projectId],
			name: "db_requests_database_id_project_id_fkey"
		}).onDelete("cascade"),
	foreignKey({
			columns: [table.userId],
			foreignColumns: [users.id],
			name: "db_requests_user_id_fkey"
		}).onDelete("set null"),
	check("db_requests_error_code_check", sql`error_code ~ '^([a-z_]{3,24}|sqlstate:[0-9A-Z]{5})$'::text`),
	check("db_requests_mode_check", sql`mode = ANY (ARRAY['read'::text, 'write'::text])`),
	check("db_requests_mode_matches_op", sql`(mode = 'write'::text) = (op = ANY (ARRAY['pg.exec'::text, 'redis.del'::text, 'redis.expire'::text]))`),
	check("db_requests_op_check", sql`op = ANY (ARRAY['pg.schema'::text, 'pg.rows'::text, 'pg.count'::text, 'pg.query'::text, 'pg.exec'::text, 'redis.scan'::text, 'redis.key'::text, 'redis.del'::text, 'redis.expire'::text, 'migrations.read'::text])`),
	check("db_requests_status_check", sql`status = ANY (ARRAY['queued'::text, 'running'::text, 'done'::text, 'failed'::text, 'cancelled'::text, 'refused'::text])`),
]);

export const dbResults = pgTable("db_results", {
	requestId: uuid("request_id").primaryKey().notNull(),
	sealedBody: bytea("sealed_body").notNull(),
	expiresAt: timestamp("expires_at", { withTimezone: true, mode: "date" }).notNull(),
}, (table) => [
	index("db_results_expiry_idx").using("btree", table.expiresAt.asc().nullsLast().op("timestamptz_ops")),
	foreignKey({
			columns: [table.requestId],
			foreignColumns: [dbRequests.id],
			name: "db_results_request_id_fkey"
		}).onDelete("cascade"),
]);

export const deploymentLogLines = pgTable("deployment_log_lines", {
	deploymentId: uuid("deployment_id").notNull(),
	seq: integer().notNull(),
	ts: timestamp({ withTimezone: true, mode: "date" }).notNull(),
	line: text().notNull(),
}, (table) => [
	index("deployment_log_lines_ts_idx").using("btree", table.ts.asc().nullsLast().op("timestamptz_ops")),
	foreignKey({
			columns: [table.deploymentId],
			foreignColumns: [deployments.id],
			name: "deployment_log_lines_deployment_id_fkey"
		}).onDelete("cascade"),
	primaryKey({ columns: [table.deploymentId, table.seq], name: "deployment_log_lines_pkey"}),
]);

export const deployments = pgTable("deployments", {
	id: uuid().default(sql`uuidv7()`).primaryKey().notNull(),
	appId: uuid("app_id").notNull(),
	buildId: uuid("build_id").notNull(),
	trigger: text().notNull(),
	status: text().default('queued').notNull(),
	imageRef: text("image_ref").notNull(),
	commitSha: text("commit_sha"),
	commitMessage: text("commit_message"),
	containerName: text("container_name"),
	containerId: text("container_id"),
	error: text(),
	// You can use { mode: "bigint" } if numbers are exceeding js number limitations
	githubDeploymentId: bigint("github_deployment_id", { mode: "number" }),
	requestedBy: uuid("requested_by"),
	createdAt: timestamp("created_at", { withTimezone: true, mode: "date" }).defaultNow().notNull(),
	startedAt: timestamp("started_at", { withTimezone: true, mode: "date" }),
	liveAt: timestamp("live_at", { withTimezone: true, mode: "date" }),
	finishedAt: timestamp("finished_at", { withTimezone: true, mode: "date" }),
	changeRequestId: uuid("change_request_id"),
}, (table) => [
	index("deployments_app_created_idx").using("btree", table.appId.asc().nullsLast().op("timestamptz_ops"), table.createdAt.desc().nullsFirst().op("timestamptz_ops")),
	index("deployments_build_idx").using("btree", table.buildId.asc().nullsLast().op("uuid_ops")),
	index("deployments_change_request_idx").using("btree", table.changeRequestId.asc().nullsLast().op("uuid_ops")).where(sql`(change_request_id IS NOT NULL)`),
	uniqueIndex("deployments_one_live_idx").using("btree", table.appId.asc().nullsLast().op("uuid_ops")).where(sql`(status = 'live'::text)`),
	foreignKey({
			columns: [table.appId],
			foreignColumns: [apps.id],
			name: "deployments_app_id_fkey"
		}).onDelete("cascade"),
	foreignKey({
			columns: [table.buildId],
			foreignColumns: [builds.id],
			name: "deployments_build_id_fkey"
		}),
	foreignKey({
			columns: [table.requestedBy],
			foreignColumns: [users.id],
			name: "deployments_requested_by_fkey"
		}).onDelete("set null"),
	unique("deployments_id_app_uk").on(table.appId, table.id),
	check("deployments_status_check", sql`status = ANY (ARRAY['queued'::text, 'deploying'::text, 'live'::text, 'superseded'::text, 'failed'::text, 'cancelled'::text])`),
	check("deployments_trigger_check", sql`trigger = ANY (ARRAY['push'::text, 'manual'::text, 'redeploy'::text, 'rollback'::text])`),
]);

export const domains = pgTable("domains", {
	id: uuid().default(sql`uuidv7()`).primaryKey().notNull(),
	appId: uuid("app_id").notNull(),
	projectId: uuid("project_id").notNull(),
	hostname: text().notNull(),
	mode: text().notNull(),
	cfAccountId: uuid("cf_account_id"),
	status: text().default('pending').notNull(),
	cfHostnameId: text("cf_hostname_id"),
	cfDnsRecordId: text("cf_dns_record_id"),
	cfZoneId: text("cf_zone_id"),
	verificationStatus: text("verification_status"),
	sslStatus: text("ssl_status"),
	records: jsonb().default([]).notNull(),
	error: text(),
	lastCheckedAt: timestamp("last_checked_at", { withTimezone: true, mode: "date" }),
	deadlineAt: timestamp("deadline_at", { withTimezone: true, mode: "date" }).notNull(),
	activatedAt: timestamp("activated_at", { withTimezone: true, mode: "date" }),
	createdBy: uuid("created_by"),
	createdAt: timestamp("created_at", { withTimezone: true, mode: "date" }).defaultNow().notNull(),
	updatedAt: timestamp("updated_at", { withTimezone: true, mode: "date" }).defaultNow().notNull(),
	isPrimary: boolean("is_primary").default(false).notNull(),
}, (table) => [
	index("domains_app_idx").using("btree", table.appId.asc().nullsLast().op("uuid_ops")),
	index("domains_cf_account_idx").using("btree", table.cfAccountId.asc().nullsLast().op("uuid_ops")).where(sql`(cf_account_id IS NOT NULL)`),
	index("domains_open_idx").using("btree", table.status.asc().nullsLast().op("text_ops")).where(sql`(status = ANY (ARRAY['pending'::text, 'removing'::text]))`),
	uniqueIndex("domains_one_primary_per_app").using("btree", table.appId.asc().nullsLast().op("uuid_ops")).where(sql`is_primary`),
	foreignKey({
			columns: [table.appId],
			foreignColumns: [apps.id],
			name: "domains_app_id_fkey"
		}).onDelete("cascade"),
	foreignKey({
			columns: [table.appId, table.projectId],
			foreignColumns: [apps.id, apps.projectId],
			name: "domains_app_id_project_id_fkey"
		}).onDelete("cascade"),
	foreignKey({
			columns: [table.cfAccountId, table.projectId],
			foreignColumns: [cfAccounts.id, cfAccounts.projectId],
			name: "domains_cf_account_id_project_id_fkey"
		}),
	foreignKey({
			columns: [table.createdBy],
			foreignColumns: [users.id],
			name: "domains_created_by_fkey"
		}).onDelete("set null"),
	unique("domains_hostname_uk").on(table.hostname),
	check("domains_account_mode", sql`(mode = 'account'::text) = (cf_account_id IS NOT NULL)`),
	check("domains_hostname_length", sql`(length(hostname) >= 1) AND (length(hostname) <= 253)`),
	check("domains_hostname_lower", sql`hostname = lower(hostname)`),
	check("domains_hostname_syntax", sql`(hostname ~ '^(\*\.)?([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$'::text) AND (hostname !~ '^[0-9.]+$'::text)`),
	check("domains_mode_check", sql`mode = ANY (ARRAY['saas'::text, 'account'::text])`),
	check("domains_primary_verified", sql`(NOT is_primary) OR ((status = 'active'::text) AND (hostname !~~ '*.%'::text))`),
	check("domains_status_check", sql`status = ANY (ARRAY['pending'::text, 'active'::text, 'failed'::text, 'removing'::text])`),
	check("domains_wildcard_mode", sql`(hostname !~~ '*.%'::text) OR (mode = 'account'::text)`),
]);

export const envVars = pgTable("env_vars", {
	id: uuid().default(sql`uuidv7()`).primaryKey().notNull(),
	projectId: uuid("project_id").notNull(),
	appId: uuid("app_id"),
	key: text().notNull(),
	sealedValue: bytea("sealed_value").notNull(),
	keyId: text("key_id").notNull(),
	createdBy: uuid("created_by"),
	createdAt: timestamp("created_at", { withTimezone: true, mode: "date" }).defaultNow().notNull(),
	updatedAt: timestamp("updated_at", { withTimezone: true, mode: "date" }).defaultNow().notNull(),
}, (table) => [
	uniqueIndex("env_vars_app_key_uk").using("btree", table.appId.asc().nullsLast().op("text_ops"), table.key.asc().nullsLast().op("uuid_ops")).where(sql`(app_id IS NOT NULL)`),
	uniqueIndex("env_vars_project_key_uk").using("btree", table.projectId.asc().nullsLast().op("uuid_ops"), table.key.asc().nullsLast().op("uuid_ops")).where(sql`(app_id IS NULL)`),
	foreignKey({
			columns: [table.appId, table.projectId],
			foreignColumns: [apps.id, apps.projectId],
			name: "env_vars_app_id_project_id_fkey"
		}).onDelete("cascade"),
	foreignKey({
			columns: [table.createdBy],
			foreignColumns: [users.id],
			name: "env_vars_created_by_fkey"
		}).onDelete("set null"),
	foreignKey({
			columns: [table.projectId],
			foreignColumns: [projects.id],
			name: "env_vars_project_id_fkey"
		}).onDelete("cascade"),
	check("env_vars_key_check", sql`(key ~ '^[A-Za-z_][A-Za-z0-9_]*$'::text) AND (length(key) <= 128) AND (key !~~ 'MODULO\_%'::text) AND (key <> ALL (ARRAY['PORT'::text, 'HOSTNAME'::text]))`),
]);

export const githubDeliveries = pgTable("github_deliveries", {
	deliveryId: uuid("delivery_id").primaryKey().notNull(),
	event: text().notNull(),
	receivedAt: timestamp("received_at", { withTimezone: true, mode: "date" }).defaultNow().notNull(),
	payload: jsonb().notNull(),
	processedAt: timestamp("processed_at", { withTimezone: true, mode: "date" }),
	bodySha256: text("body_sha256"),
}, (table) => [
	index("github_deliveries_received_idx").using("btree", table.receivedAt.asc().nullsLast().op("timestamptz_ops")),
	uniqueIndex("github_deliveries_body_sha256_uk").using("btree", table.bodySha256.asc().nullsLast().op("text_ops")),
	check("github_deliveries_body_sha256_check", sql`body_sha256 ~ '^[0-9a-f]{64}$'::text`),
]);

export const githubInstallations = pgTable("github_installations", {
	// You can use { mode: "bigint" } if numbers are exceeding js number limitations
	installationId: bigint("installation_id", { mode: "number" }).primaryKey().notNull(),
	accountLogin: text("account_login").notNull(),
	accountType: text("account_type").notNull(),
	suspendedAt: timestamp("suspended_at", { withTimezone: true, mode: "date" }),
	createdAt: timestamp("created_at", { withTimezone: true, mode: "date" }).defaultNow().notNull(),
	updatedAt: timestamp("updated_at", { withTimezone: true, mode: "date" }).defaultNow().notNull(),
}, (table) => [
	check("github_installations_account_type_check", sql`account_type = ANY (ARRAY['User'::text, 'Organization'::text])`),
]);

export const githubRepos = pgTable("github_repos", {
	// You can use { mode: "bigint" } if numbers are exceeding js number limitations
	repoId: bigint("repo_id", { mode: "number" }).primaryKey().notNull(),
	// You can use { mode: "bigint" } if numbers are exceeding js number limitations
	installationId: bigint("installation_id", { mode: "number" }).notNull(),
	fullName: text("full_name").notNull(),
	private: boolean().notNull(),
	defaultBranch: text("default_branch").notNull(),
	updatedAt: timestamp("updated_at", { withTimezone: true, mode: "date" }).defaultNow().notNull(),
}, (table) => [
	index("github_repos_full_name_idx").using("btree", sql`lower(full_name)`),
	index("github_repos_installation_idx").using("btree", table.installationId.asc().nullsLast().op("int8_ops")),
	foreignKey({
			columns: [table.installationId],
			foreignColumns: [githubInstallations.installationId],
			name: "github_repos_installation_id_fkey"
		}).onDelete("cascade"),
]);

export const gooseDbVersionIdSeq = pgSequence("goose_db_version_id_seq", {  startWith: "1", increment: "1", minValue: "1", maxValue: "2147483647", cache: "1", cycle: false })

export const jobs = pgTable("jobs", {
	// You can use { mode: "bigint" } if numbers are exceeding js number limitations
	id: bigint({ mode: "number" }).primaryKey().generatedAlwaysAsIdentity({ name: "jobs_id_seq", startWith: 1, increment: 1, minValue: 1, maxValue: 9223372036854775807, cache: 1 }),
	type: text().notNull(),
	payload: jsonb().default({}).notNull(),
	projectId: uuid("project_id"),
	requestedBy: uuid("requested_by"),
	status: text().default('queued').notNull(),
	attempts: integer().default(0).notNull(),
	lockedBy: text("locked_by"),
	lockedAt: timestamp("locked_at", { withTimezone: true, mode: "date" }),
	runAfter: timestamp("run_after", { withTimezone: true, mode: "date" }).defaultNow().notNull(),
	error: text(),
	createdAt: timestamp("created_at", { withTimezone: true, mode: "date" }).defaultNow().notNull(),
	updatedAt: timestamp("updated_at", { withTimezone: true, mode: "date" }).defaultNow().notNull(),
	finishedAt: timestamp("finished_at", { withTimezone: true, mode: "date" }),
	heartbeatAt: timestamp("heartbeat_at", { withTimezone: true, mode: "date" }),
	maxAttempts: integer("max_attempts").default(3).notNull(),
}, (table) => [
	index("jobs_heartbeat_idx").using("btree", table.heartbeatAt.asc().nullsLast().op("timestamptz_ops")).where(sql`(status = 'running'::text)`),
	index("jobs_obs_sweep_idx").using("btree", table.finishedAt.asc().nullsLast().op("timestamptz_ops")).where(sql`((type = ANY (ARRAY['logs_query'::text, 'metrics_query'::text, 'logs_tail'::text])) AND (status = ANY (ARRAY['succeeded'::text, 'failed'::text, 'cancelled'::text])))`),
	index("jobs_project_idx").using("btree", table.projectId.asc().nullsLast().op("timestamptz_ops"), table.createdAt.desc().nullsFirst().op("timestamptz_ops")),
	index("jobs_queued_idx").using("btree", table.runAfter.asc().nullsLast().op("int8_ops"), table.id.asc().nullsLast().op("int8_ops")).where(sql`(status = 'queued'::text)`),
	index("jobs_queued_type_idx").using("btree", table.type.asc().nullsLast().op("text_ops")).where(sql`(status = 'queued'::text)`),
	foreignKey({
			columns: [table.projectId],
			foreignColumns: [projects.id],
			name: "jobs_project_id_fkey"
		}).onDelete("cascade"),
	foreignKey({
			columns: [table.requestedBy],
			foreignColumns: [users.id],
			name: "jobs_requested_by_fkey"
		}).onDelete("set null"),
	check("jobs_attempts_check", sql`attempts >= 0`),
	check("jobs_max_attempts_check", sql`max_attempts >= 1`),
	check("jobs_status_check", sql`status = ANY (ARRAY['queued'::text, 'running'::text, 'succeeded'::text, 'failed'::text, 'cancelled'::text])`),
]);

export const memberships = pgTable("memberships", {
	id: uuid().default(sql`uuidv7()`).primaryKey().notNull(),
	projectId: uuid("project_id").notNull(),
	userId: uuid("user_id").notNull(),
	role: text().notNull(),
	createdAt: timestamp("created_at", { withTimezone: true, mode: "date" }).defaultNow().notNull(),
	updatedAt: timestamp("updated_at", { withTimezone: true, mode: "date" }).defaultNow().notNull(),
}, (table) => [
	index("memberships_user_id_idx").using("btree", table.userId.asc().nullsLast().op("uuid_ops")),
	foreignKey({
			columns: [table.projectId],
			foreignColumns: [projects.id],
			name: "memberships_project_id_fkey"
		}).onDelete("cascade"),
	foreignKey({
			columns: [table.userId],
			foreignColumns: [users.id],
			name: "memberships_user_id_fkey"
		}).onDelete("cascade"),
	unique("memberships_project_id_user_id_key").on(table.projectId, table.userId),
	check("memberships_role_check", sql`role = ANY (ARRAY['owner'::text, 'admin'::text, 'developer'::text, 'viewer'::text])`),
]);

export const obsRequests = pgTable("obs_requests", {
	id: uuid().default(sql`uuidv7()`).primaryKey().notNull(),
	projectId: uuid("project_id").notNull(),
	appId: uuid("app_id"),
	databaseId: uuid("database_id"),
	userId: uuid("user_id"),
	kind: text().notNull(),
	status: text().default('queued').notNull(),
	cancelRequested: boolean("cancel_requested").default(false).notNull(),
	sealedInput: bytea("sealed_input"),
	keyId: text("key_id"),
	createdAt: timestamp("created_at", { withTimezone: true, mode: "date" }).defaultNow().notNull(),
	startedAt: timestamp("started_at", { withTimezone: true, mode: "date" }),
	finishedAt: timestamp("finished_at", { withTimezone: true, mode: "date" }),
	lastSeenAt: timestamp("last_seen_at", { withTimezone: true, mode: "date" }),
	errorCode: text("error_code"),
	rowCount: integer("row_count"),
	bytes: integer(),
	ms: integer(),
}, (table) => [
	index("obs_requests_app_idx").using("btree", table.appId.asc().nullsLast().op("uuid_ops")),
	index("obs_requests_created_idx").using("btree", table.createdAt.asc().nullsLast().op("timestamptz_ops")),
	index("obs_requests_database_idx").using("btree", table.databaseId.asc().nullsLast().op("uuid_ops")),
	index("obs_requests_tail_open_idx").using("btree", table.appId.asc().nullsLast().op("uuid_ops"), table.databaseId.asc().nullsLast().op("uuid_ops")).where(sql`((kind = 'tail'::text) AND (status = ANY (ARRAY['queued'::text, 'running'::text])))`),
	index("obs_requests_user_open_idx").using("btree", table.userId.asc().nullsLast().op("uuid_ops"), table.kind.asc().nullsLast().op("uuid_ops")).where(sql`(status = ANY (ARRAY['queued'::text, 'running'::text]))`),
	index("obs_requests_user_rate_idx").using("btree", table.userId.asc().nullsLast().op("timestamptz_ops"), table.createdAt.asc().nullsLast().op("uuid_ops")),
	foreignKey({
			columns: [table.appId, table.projectId],
			foreignColumns: [apps.id, apps.projectId],
			name: "obs_requests_app_id_project_id_fkey"
		}).onDelete("cascade"),
	foreignKey({
			columns: [table.databaseId, table.projectId],
			foreignColumns: [databases.id, databases.projectId],
			name: "obs_requests_database_id_project_id_fkey"
		}).onDelete("cascade"),
	foreignKey({
			columns: [table.userId],
			foreignColumns: [users.id],
			name: "obs_requests_user_id_fkey"
		}).onDelete("set null"),
	check("obs_requests_error_code_check", sql`error_code ~ '^[a-z_]{3,24}$'::text`),
	check("obs_requests_kind_check", sql`kind = ANY (ARRAY['logs'::text, 'metrics'::text, 'tail'::text])`),
	check("obs_requests_one_target", sql`(app_id IS NOT NULL) <> (database_id IS NOT NULL)`),
	check("obs_requests_status_check", sql`status = ANY (ARRAY['queued'::text, 'running'::text, 'done'::text, 'failed'::text, 'cancelled'::text, 'refused'::text, 'ended'::text])`),
]);

export const obsResults = pgTable("obs_results", {
	requestId: uuid("request_id").notNull(),
	seq: integer().default(0).notNull(),
	sealedBody: bytea("sealed_body").notNull(),
	expiresAt: timestamp("expires_at", { withTimezone: true, mode: "date" }).notNull(),
}, (table) => [
	index("obs_results_expiry_idx").using("btree", table.expiresAt.asc().nullsLast().op("timestamptz_ops")),
	foreignKey({
			columns: [table.requestId],
			foreignColumns: [obsRequests.id],
			name: "obs_results_request_id_fkey"
		}).onDelete("cascade"),
	primaryKey({ columns: [table.requestId, table.seq], name: "obs_results_pkey"}),
	check("obs_results_seq_check", sql`seq >= 0`),
]);

export const platformKeys = pgTable("platform_keys", {
	name: text().primaryKey().notNull(),
	keyId: text("key_id").notNull(),
	publicKey: bytea("public_key").notNull(),
	createdAt: timestamp("created_at", { withTimezone: true, mode: "date" }).defaultNow().notNull(),
}, (table) => [
	check("platform_keys_public_key_check", sql`octet_length(public_key) = 32`),
]);

export const platformSettings = pgTable("platform_settings", {
	id: boolean().default(true).primaryKey().notNull(),
	baseDomain: text("base_domain").notNull(),
	updatedAt: timestamp("updated_at", { withTimezone: true, mode: "date" }).defaultNow().notNull(),
}, (table) => [
	check("platform_settings_base_domain_syntax", sql`((length(base_domain) >= 1) AND (length(base_domain) <= 253)) AND (base_domain ~ '^([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$'::text)`),
	check("platform_settings_one_row", sql`CHECK (id)`),
]);

export const platformStats = pgTable("platform_stats", {
	id: smallint().primaryKey().notNull(),
	sampledAt: timestamp("sampled_at", { withTimezone: true, mode: "date" }).notNull(),
	// You can use { mode: "bigint" } if numbers are exceeding js number limitations
	diskTotalBytes: bigint("disk_total_bytes", { mode: "number" }),
	// You can use { mode: "bigint" } if numbers are exceeding js number limitations
	diskFreeBytes: bigint("disk_free_bytes", { mode: "number" }),
	// You can use { mode: "bigint" } if numbers are exceeding js number limitations
	imagesBytes: bigint("images_bytes", { mode: "number" }),
	// You can use { mode: "bigint" } if numbers are exceeding js number limitations
	buildCacheBytes: bigint("build_cache_bytes", { mode: "number" }),
	// You can use { mode: "bigint" } if numbers are exceeding js number limitations
	volumesBytes: bigint("volumes_bytes", { mode: "number" }),
	// You can use { mode: "bigint" } if numbers are exceeding js number limitations
	hostMemTotalBytes: bigint("host_mem_total_bytes", { mode: "number" }),
	// You can use { mode: "bigint" } if numbers are exceeding js number limitations
	hostMemAvailBytes: bigint("host_mem_avail_bytes", { mode: "number" }),
	cpuBusyPct: numeric("cpu_busy_pct", { precision: 5, scale:  2 }),
	load1: numeric({ precision: 8, scale:  2 }),
	sourceErrors: text("source_errors").array().default(sql`'{}'`).notNull(),
}, (table) => [
	check("platform_stats_build_cache_bytes_check", sql`build_cache_bytes >= 0`),
	check("platform_stats_cpu_busy_pct_check", sql`(cpu_busy_pct >= (0)::numeric) AND (cpu_busy_pct <= (100)::numeric)`),
	check("platform_stats_disk_free_bytes_check", sql`disk_free_bytes >= 0`),
	check("platform_stats_disk_total_bytes_check", sql`disk_total_bytes >= 0`),
	check("platform_stats_host_mem_avail_bytes_check", sql`host_mem_avail_bytes >= 0`),
	check("platform_stats_host_mem_total_bytes_check", sql`host_mem_total_bytes >= 0`),
	check("platform_stats_id_check", sql`id = 1`),
	check("platform_stats_images_bytes_check", sql`images_bytes >= 0`),
	check("platform_stats_load1_check", sql`load1 >= (0)::numeric`),
	check("platform_stats_volumes_bytes_check", sql`volumes_bytes >= 0`),
]);

export const projectBackupTargets = pgTable("project_backup_targets", {
	projectId: uuid("project_id").primaryKey().notNull(),
	endpoint: text().notNull(),
	bucket: text().notNull(),
	region: text().default('auto').notNull(),
	prefix: text().default('modulo/').notNull(),
	sealedCredentials: bytea("sealed_credentials").notNull(),
	keyId: text("key_id").notNull(),
	ageRecipient: text("age_recipient").notNull(),
	recipientFingerprint: text("recipient_fingerprint").notNull(),
	includeRedis: boolean("include_redis").default(false).notNull(),
	enabled: boolean().default(true).notNull(),
	configRev: integer("config_rev").default(1).notNull(),
	testedAt: timestamp("tested_at", { withTimezone: true, mode: "date" }),
	testOk: boolean("test_ok"),
	testErrorCode: text("test_error_code"),
	createdAt: timestamp("created_at", { withTimezone: true, mode: "date" }).defaultNow().notNull(),
	updatedAt: timestamp("updated_at", { withTimezone: true, mode: "date" }).defaultNow().notNull(),
	updatedBy: uuid("updated_by"),
}, (table) => [
	foreignKey({
			columns: [table.projectId],
			foreignColumns: [projects.id],
			name: "project_backup_targets_project_id_fkey"
		}).onDelete("cascade"),
	foreignKey({
			columns: [table.updatedBy],
			foreignColumns: [users.id],
			name: "project_backup_targets_updated_by_fkey"
		}).onDelete("set null"),
	check("project_backup_targets_age_recipient_check", sql`age_recipient ~ '^age1[02-9ac-hj-np-z]{58}$'::text`),
	check("project_backup_targets_bucket_check", sql`(bucket ~ '^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$'::text) AND (bucket !~ '\.\.'::text)`),
	check("project_backup_targets_config_rev_check", sql`config_rev >= 1`),
	check("project_backup_targets_endpoint_check", sql`endpoint ~ '^https://[A-Za-z0-9]([A-Za-z0-9.-]{0,251}[A-Za-z0-9])?(:[0-9]{1,5})?$'::text`),
	check("project_backup_targets_key_id_check", sql`(length(key_id) >= 1) AND (length(key_id) <= 64)`),
	check("project_backup_targets_prefix_check", sql`(prefix ~ '^[A-Za-z0-9._/-]{1,128}$'::text) AND (prefix ~~ '%/'::text) AND (prefix !~ '\.\.'::text) AND (prefix !~~ '/%'::text)`),
	check("project_backup_targets_recipient_fingerprint_check", sql`recipient_fingerprint ~ '^[0-9a-f]{12}$'::text`),
	check("project_backup_targets_region_check", sql`region ~ '^[a-z0-9-]{1,32}$'::text`),
	check("project_backup_targets_sealed_credentials_check", sql`(octet_length(sealed_credentials) >= 49) AND (octet_length(sealed_credentials) <= 2048)`),
	check("project_backup_targets_test_error_code_check", sql`test_error_code ~ '^[a-z_]{3,32}$'::text`),
	check("project_backup_targets_test_shape", sql`((test_ok IS NULL) AND (tested_at IS NULL) AND (test_error_code IS NULL)) OR ((test_ok IS NOT NULL) AND (tested_at IS NOT NULL))`),
]);

export const projectInvites = pgTable("project_invites", {
	id: uuid().default(sql`uuidv7()`).primaryKey().notNull(),
	projectId: uuid("project_id").notNull(),
	githubLogin: text("github_login").notNull(),
	role: text().notNull(),
	invitedBy: uuid("invited_by"),
	createdAt: timestamp("created_at", { withTimezone: true, mode: "date" }).defaultNow().notNull(),
	acceptedAt: timestamp("accepted_at", { withTimezone: true, mode: "date" }),
	revokedAt: timestamp("revoked_at", { withTimezone: true, mode: "date" }),
}, (table) => [
	index("project_invites_login_idx").using("btree", table.githubLogin.asc().nullsLast().op("text_ops")).where(sql`((accepted_at IS NULL) AND (revoked_at IS NULL))`),
	uniqueIndex("project_invites_pending_key").using("btree", table.projectId.asc().nullsLast().op("text_ops"), table.githubLogin.asc().nullsLast().op("text_ops")).where(sql`((accepted_at IS NULL) AND (revoked_at IS NULL))`),
	foreignKey({
			columns: [table.invitedBy],
			foreignColumns: [users.id],
			name: "project_invites_invited_by_fkey"
		}).onDelete("set null"),
	foreignKey({
			columns: [table.projectId],
			foreignColumns: [projects.id],
			name: "project_invites_project_id_fkey"
		}).onDelete("cascade"),
	check("project_invites_check", sql`(accepted_at IS NULL) OR (revoked_at IS NULL)`),
	check("project_invites_github_login_check", sql`(github_login = lower(github_login)) AND (github_login <> ''::text)`),
	check("project_invites_role_check", sql`role = ANY (ARRAY['owner'::text, 'admin'::text, 'developer'::text, 'viewer'::text])`),
]);

export const projects = pgTable("projects", {
	id: uuid().default(sql`uuidv7()`).primaryKey().notNull(),
	slug: text().notNull(),
	name: text().notNull(),
	createdBy: uuid("created_by"),
	createdAt: timestamp("created_at", { withTimezone: true, mode: "date" }).defaultNow().notNull(),
	updatedAt: timestamp("updated_at", { withTimezone: true, mode: "date" }).defaultNow().notNull(),
	subnetIndex: integer("subnet_index"),
}, (table) => [
	foreignKey({
			columns: [table.createdBy],
			foreignColumns: [users.id],
			name: "projects_created_by_fkey"
		}).onDelete("set null"),
	unique("projects_slug_key").on(table.slug),
	unique("projects_subnet_index_key").on(table.subnetIndex),
	check("projects_name_check", sql`(length(btrim(name)) >= 1) AND (length(btrim(name)) <= 80)`),
	check("projects_slug_check", sql`(slug ~ '^[a-z0-9]([a-z0-9-]*[a-z0-9])?$'::text) AND (length(slug) <= 40) AND (slug !~ '--'::text)`),
	check("projects_subnet_index_check", sql`(subnet_index >= 1) AND (subnet_index <= 254)`),
]);

export const releaseLogLines = pgTable("release_log_lines", {
	runId: uuid("run_id").notNull(),
	seq: integer().notNull(),
	ts: timestamp({ withTimezone: true, mode: "date" }).notNull(),
	line: text().notNull(),
}, (table) => [
	index("release_log_lines_ts_idx").using("btree", table.ts.asc().nullsLast().op("timestamptz_ops")),
	foreignKey({
			columns: [table.runId],
			foreignColumns: [releaseRuns.id],
			name: "release_log_lines_run_id_fkey"
		}).onDelete("cascade"),
	primaryKey({ columns: [table.runId, table.seq], name: "release_log_lines_pkey"}),
]);

export const releaseRuns = pgTable("release_runs", {
	id: uuid().default(sql`uuidv7()`).primaryKey().notNull(),
	appId: uuid("app_id").notNull(),
	projectId: uuid("project_id").notNull(),
	kind: text().notNull(),
	deploymentId: uuid("deployment_id"),
	status: text().default('queued').notNull(),
	command: text(),
	commitSha: text("commit_sha"),
	exitCode: integer("exit_code"),
	errorCode: text("error_code"),
	requestedBy: uuid("requested_by"),
	changeRequestId: uuid("change_request_id"),
	snapshotId: uuid("snapshot_id"),
	logFromSeq: integer("log_from_seq"),
	logToSeq: integer("log_to_seq"),
	startedAt: timestamp("started_at", { withTimezone: true, mode: "date" }),
	finishedAt: timestamp("finished_at", { withTimezone: true, mode: "date" }),
	createdAt: timestamp("created_at", { withTimezone: true, mode: "date" }).defaultNow().notNull(),
	appsStopped: uuid("apps_stopped").array().default(sql`'{}'`).notNull(),
}, (table) => [
	index("release_runs_app_idx").using("btree", table.appId.asc().nullsLast().op("uuid_ops"), table.createdAt.desc().nullsFirst().op("uuid_ops")),
	index("release_runs_deployment_idx").using("btree", table.deploymentId.asc().nullsLast().op("uuid_ops")).where(sql`(deployment_id IS NOT NULL)`),
	index("release_runs_project_idx").using("btree", table.projectId.asc().nullsLast().op("uuid_ops"), table.createdAt.desc().nullsFirst().op("timestamptz_ops")),
	index("release_runs_request_idx").using("btree", table.changeRequestId.asc().nullsLast().op("uuid_ops")).where(sql`(change_request_id IS NOT NULL)`),
	uniqueIndex("release_runs_one_action").using("btree", table.appId.asc().nullsLast().op("uuid_ops")).where(sql`((kind <> 'release'::text) AND (status = ANY (ARRAY['queued'::text, 'running'::text])))`),
	foreignKey({
			columns: [table.appId, table.projectId],
			foreignColumns: [apps.id, apps.projectId],
			name: "release_runs_app_id_project_id_fkey"
		}).onDelete("cascade"),
	foreignKey({
			columns: [table.deploymentId, table.appId],
			foreignColumns: [deployments.id, deployments.appId],
			name: "release_runs_deployment_id_app_id_fkey"
		}).onDelete("cascade"),
	foreignKey({
			columns: [table.requestedBy],
			foreignColumns: [users.id],
			name: "release_runs_requested_by_fkey"
		}).onDelete("set null"),
	unique("release_runs_id_app_uk").on(table.appId, table.id),
	check("release_runs_command_check", sql`(command IS NULL) OR (((char_length(command) >= 1) AND (char_length(command) <= 1024)) AND (command !~ '[\u0001-\u001f\u007f-\u009f]'::text))`),
	check("release_runs_commit_sha_check", sql`commit_sha ~ '^[0-9a-f]{40}$'::text`),
	check("release_runs_error_code_check", sql`error_code ~ '^[a-z][a-z0-9_]{0,39}$'::text`),
	check("release_runs_exit_code_check", sql`(exit_code >= 0) AND (exit_code <= 255)`),
	check("release_runs_finished", sql`(status = ANY (ARRAY['queued'::text, 'running'::text])) = (finished_at IS NULL)`),
	check("release_runs_kind_check", sql`kind = ANY (ARRAY['release'::text, 'rollback_command'::text, 'restore'::text])`),
	check("release_runs_kind_command", sql`(kind = 'restore'::text) = (command IS NULL)`),
	check("release_runs_kind_deployment", sql`(kind = 'release'::text) = (deployment_id IS NOT NULL)`),
	check("release_runs_kind_logs", sql`(kind = 'release'::text) OR ((log_from_seq IS NULL) AND (log_to_seq IS NULL))`),
	check("release_runs_kind_snapshot", sql`(kind = 'restore'::text) OR (snapshot_id IS NULL)`),
	check("release_runs_log_from_seq_check", sql`log_from_seq >= 0`),
	check("release_runs_log_range", sql`(log_to_seq IS NULL) OR ((log_from_seq IS NOT NULL) AND (log_to_seq >= log_from_seq))`),
	check("release_runs_log_to_seq_check", sql`log_to_seq >= 0`),
	check("release_runs_status_check", sql`status = ANY (ARRAY['queued'::text, 'running'::text, 'succeeded'::text, 'failed'::text, 'timed_out'::text, 'cancelled'::text, 'skipped'::text])`),
]);

export const releaseSnapshots = pgTable("release_snapshots", {
	id: uuid().default(sql`uuidv7()`).primaryKey().notNull(),
	databaseId: uuid("database_id").notNull(),
	appId: uuid("app_id").notNull(),
	projectId: uuid("project_id").notNull(),
	releaseRunId: uuid("release_run_id"),
	kind: text().notNull(),
	status: text().default('writing').notNull(),
	// You can use { mode: "bigint" } if numbers are exceeding js number limitations
	bytes: bigint({ mode: "number" }),
	// You can use { mode: "bigint" } if numbers are exceeding js number limitations
	plainBytes: bigint("plain_bytes", { mode: "number" }),
	sha256: text(),
	keyId: text("key_id"),
	pgMajor: integer("pg_major"),
	fileName: text("file_name"),
	createdAt: timestamp("created_at", { withTimezone: true, mode: "date" }).defaultNow().notNull(),
	prunedAt: timestamp("pruned_at", { withTimezone: true, mode: "date" }),
}, (table) => [
	index("release_snapshots_app_idx").using("btree", table.appId.asc().nullsLast().op("timestamptz_ops"), table.createdAt.desc().nullsFirst().op("uuid_ops")),
	index("release_snapshots_db_idx").using("btree", table.databaseId.asc().nullsLast().op("uuid_ops"), table.createdAt.desc().nullsFirst().op("uuid_ops")),
	index("release_snapshots_run_idx").using("btree", table.releaseRunId.asc().nullsLast().op("uuid_ops")).where(sql`(release_run_id IS NOT NULL)`),
	foreignKey({
			columns: [table.appId, table.projectId],
			foreignColumns: [apps.id, apps.projectId],
			name: "release_snapshots_app_id_project_id_fkey"
		}).onDelete("cascade"),
	foreignKey({
			columns: [table.databaseId, table.projectId],
			foreignColumns: [databases.id, databases.projectId],
			name: "release_snapshots_database_id_project_id_fkey"
		}).onDelete("cascade"),
	foreignKey({
			columns: [table.releaseRunId, table.appId],
			foreignColumns: [releaseRuns.id, releaseRuns.appId],
			name: "release_snapshots_release_run_id_app_id_fkey"
		}).onDelete("set null"),
	unique("release_snapshots_file_uk").on(table.fileName),
	unique("release_snapshots_id_app_uk").on(table.appId, table.id),
	check("release_snapshots_bytes_check", sql`bytes >= 0`),
	check("release_snapshots_file_name_check", sql`file_name ~ '^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}\.dump\.age$'::text`),
	check("release_snapshots_key_id_check", sql`key_id ~ '^[0-9a-f]{12}$'::text`),
	check("release_snapshots_kind_check", sql`kind = ANY (ARRAY['pre_release'::text, 'pre_restore'::text])`),
	check("release_snapshots_pg_major_check", sql`(pg_major >= 9) AND (pg_major <= 99)`),
	check("release_snapshots_plain_bytes_check", sql`plain_bytes >= 0`),
	check("release_snapshots_pruned", sql`(status = 'pruned'::text) = (pruned_at IS NOT NULL)`),
	check("release_snapshots_ready", sql`(status <> 'ready'::text) OR ((bytes IS NOT NULL) AND (plain_bytes IS NOT NULL) AND (sha256 IS NOT NULL) AND (key_id IS NOT NULL) AND (pg_major IS NOT NULL) AND (file_name IS NOT NULL))`),
	check("release_snapshots_sha256_check", sql`sha256 ~ '^[0-9a-f]{64}$'::text`),
	check("release_snapshots_status_check", sql`status = ANY (ARRAY['writing'::text, 'ready'::text, 'failed'::text, 'skipped_too_large'::text, 'pruned'::text])`),
]);

export const restoreRequests = pgTable("restore_requests", {
	id: uuid().default(sql`uuidv7()`).primaryKey().notNull(),
	projectId: uuid("project_id").notNull(),
	backupId: uuid("backup_id").notNull(),
	target: text().notNull(),
	targetDatabaseId: uuid("target_database_id"),
	userId: uuid("user_id"),
	status: text().default('queued').notNull(),
	sealedInput: bytea("sealed_input"),
	keyId: text("key_id"),
	errorCode: text("error_code"),
	createdAt: timestamp("created_at", { withTimezone: true, mode: "date" }).defaultNow().notNull(),
	startedAt: timestamp("started_at", { withTimezone: true, mode: "date" }),
	finishedAt: timestamp("finished_at", { withTimezone: true, mode: "date" }),
	attempt: smallint().default(0).notNull(),
	scratchRemoved: boolean("scratch_removed").default(false).notNull(),
}, (table) => [
	index("restore_requests_open_idx").using("btree", table.createdAt.asc().nullsLast().op("timestamptz_ops")).where(sql`(status = ANY (ARRAY['queued'::text, 'running'::text]))`),
	index("restore_requests_project_idx").using("btree", table.projectId.asc().nullsLast().op("timestamptz_ops"), table.createdAt.desc().nullsFirst().op("timestamptz_ops")),
	foreignKey({
			columns: [table.backupId],
			foreignColumns: [backups.id],
			name: "restore_requests_backup_id_fkey"
		}).onDelete("cascade"),
	foreignKey({
			columns: [table.projectId],
			foreignColumns: [projects.id],
			name: "restore_requests_project_id_fkey"
		}).onDelete("cascade"),
	foreignKey({
			columns: [table.userId],
			foreignColumns: [users.id],
			name: "restore_requests_user_id_fkey"
		}).onDelete("set null"),
	check("restore_requests_attempt_check", sql`(attempt >= 0) AND (attempt <= 3)`),
	check("restore_requests_error_code_check", sql`error_code ~ '^[a-z_]{3,32}$'::text`),
	check("restore_requests_key_id_check", sql`(length(key_id) >= 1) AND (length(key_id) <= 64)`),
	check("restore_requests_no_key_when_finished", sql`(status = ANY (ARRAY['queued'::text, 'running'::text])) OR (sealed_input IS NULL)`),
	check("restore_requests_sealed_input_check", sql`octet_length(sealed_input) <= 4096`),
	check("restore_requests_status_check", sql`status = ANY (ARRAY['queued'::text, 'running'::text, 'done'::text, 'failed'::text])`),
	check("restore_requests_target_check", sql`target = ANY (ARRAY['scratch'::text, 'same'::text])`),
]);

export const sessions = pgTable("sessions", {
	id: uuid().default(sql`uuidv7()`).primaryKey().notNull(),
	userId: uuid("user_id").notNull(),
	token: text().notNull(),
	expiresAt: timestamp("expires_at", { withTimezone: true, mode: "date" }).notNull(),
	ipAddress: text("ip_address"),
	userAgent: text("user_agent"),
	createdAt: timestamp("created_at", { withTimezone: true, mode: "date" }).defaultNow().notNull(),
	updatedAt: timestamp("updated_at", { withTimezone: true, mode: "date" }).defaultNow().notNull(),
}, (table) => [
	index("sessions_user_id_idx").using("btree", table.userId.asc().nullsLast().op("uuid_ops")),
	foreignKey({
			columns: [table.userId],
			foreignColumns: [users.id],
			name: "sessions_user_id_fkey"
		}).onDelete("cascade"),
	unique("sessions_token_key").on(table.token),
]);

export const systemBackupSettings = pgTable("system_backup_settings", {
	id: smallint().default(1).primaryKey().notNull(),
	endpoint: text().notNull(),
	bucket: text().notNull(),
	region: text().default('auto').notNull(),
	prefix: text().default('modulo/').notNull(),
	sealedCredentials: bytea("sealed_credentials").notNull(),
	keyId: text("key_id").notNull(),
	ageRecipientDb: text("age_recipient_db").notNull(),
	ageRecipientKeys: text("age_recipient_keys").notNull(),
	fingerprintDb: text("fingerprint_db").notNull(),
	fingerprintKeys: text("fingerprint_keys").notNull(),
	enabled: boolean().default(true).notNull(),
	configRev: integer("config_rev").default(1).notNull(),
	testedAt: timestamp("tested_at", { withTimezone: true, mode: "date" }),
	testOk: boolean("test_ok"),
	testErrorCode: text("test_error_code"),
	createdAt: timestamp("created_at", { withTimezone: true, mode: "date" }).defaultNow().notNull(),
	updatedAt: timestamp("updated_at", { withTimezone: true, mode: "date" }).defaultNow().notNull(),
	updatedBy: uuid("updated_by"),
}, (table) => [
	foreignKey({
			columns: [table.updatedBy],
			foreignColumns: [users.id],
			name: "system_backup_settings_updated_by_fkey"
		}).onDelete("set null"),
	check("system_backup_settings_age_recipient_db_check", sql`age_recipient_db ~ '^age1[02-9ac-hj-np-z]{58}$'::text`),
	check("system_backup_settings_age_recipient_keys_check", sql`age_recipient_keys ~ '^age1[02-9ac-hj-np-z]{58}$'::text`),
	check("system_backup_settings_bucket_check", sql`(bucket ~ '^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$'::text) AND (bucket !~ '\.\.'::text)`),
	check("system_backup_settings_config_rev_check", sql`config_rev >= 1`),
	check("system_backup_settings_endpoint_check", sql`endpoint ~ '^https://[A-Za-z0-9]([A-Za-z0-9.-]{0,251}[A-Za-z0-9])?(:[0-9]{1,5})?$'::text`),
	check("system_backup_settings_fingerprint_db_check", sql`fingerprint_db ~ '^[0-9a-f]{12}$'::text`),
	check("system_backup_settings_fingerprint_keys_check", sql`fingerprint_keys ~ '^[0-9a-f]{12}$'::text`),
	check("system_backup_settings_id_check", sql`id = 1`),
	check("system_backup_settings_key_id_check", sql`(length(key_id) >= 1) AND (length(key_id) <= 64)`),
	check("system_backup_settings_prefix_check", sql`(prefix ~ '^[A-Za-z0-9._/-]{1,128}$'::text) AND (prefix ~~ '%/'::text) AND (prefix !~ '\.\.'::text) AND (prefix !~~ '/%'::text)`),
	check("system_backup_settings_region_check", sql`region ~ '^[a-z0-9-]{1,32}$'::text`),
	check("system_backup_settings_sealed_credentials_check", sql`(octet_length(sealed_credentials) >= 49) AND (octet_length(sealed_credentials) <= 2048)`),
	check("system_backup_settings_test_error_code_check", sql`test_error_code ~ '^[a-z_]{3,32}$'::text`),
	check("system_backup_settings_test_shape", sql`((test_ok IS NULL) AND (tested_at IS NULL) AND (test_error_code IS NULL)) OR ((test_ok IS NOT NULL) AND (tested_at IS NOT NULL))`),
]);

export const systemBackups = pgTable("system_backups", {
	id: uuid().default(sql`uuidv7()`).primaryKey().notNull(),
	kind: text().notNull(),
	scheduleKind: text("schedule_kind").notNull(),
	status: text().default('running').notNull(),
	runId: uuid("run_id").notNull(),
	objectKey: text("object_key"),
	// You can use { mode: "bigint" } if numbers are exceeding js number limitations
	sizeBytes: bigint("size_bytes", { mode: "number" }),
	sha256: bytea("sha256"),
	recipientFingerprint: text("recipient_fingerprint"),
	errorCode: text("error_code"),
	requestedBy: uuid("requested_by"),
	createdAt: timestamp("created_at", { withTimezone: true, mode: "date" }).defaultNow().notNull(),
	finishedAt: timestamp("finished_at", { withTimezone: true, mode: "date" }),
	prunedAt: timestamp("pruned_at", { withTimezone: true, mode: "date" }),
}, (table) => [
	index("system_backups_kind_idx").using("btree", table.kind.asc().nullsLast().op("text_ops"), table.createdAt.desc().nullsFirst().op("text_ops")),
	index("system_backups_run_idx").using("btree", table.runId.asc().nullsLast().op("uuid_ops")),
	foreignKey({
			columns: [table.requestedBy],
			foreignColumns: [users.id],
			name: "system_backups_requested_by_fkey"
		}).onDelete("set null"),
	check("system_backups_done_has_object", sql`(status <> 'done'::text) OR ((object_key IS NOT NULL) AND (size_bytes IS NOT NULL) AND (sha256 IS NOT NULL))`),
	check("system_backups_error_code_check", sql`error_code ~ '^[a-z_]{3,32}$'::text`),
	check("system_backups_kind_check", sql`kind = ANY (ARRAY['db'::text, 'keys'::text, 'routes'::text])`),
	check("system_backups_object_key_check", sql`length(object_key) <= 1024`),
	check("system_backups_recipient_fingerprint_check", sql`recipient_fingerprint ~ '^[0-9a-f]{12}$'::text`),
	check("system_backups_schedule_kind_check", sql`schedule_kind = ANY (ARRAY['daily'::text, 'weekly'::text, 'manual'::text])`),
	check("system_backups_sha256_check", sql`octet_length(sha256) = 32`),
	check("system_backups_size_bytes_check", sql`size_bytes >= 0`),
	check("system_backups_status_check", sql`status = ANY (ARRAY['running'::text, 'done'::text, 'failed'::text, 'pruned'::text])`),
]);

export const userEmails = pgTable("user_emails", {
	id: uuid().default(sql`uuidv7()`).primaryKey().notNull(),
	userId: uuid("user_id").notNull(),
	email: text().notNull(),
	verified: boolean().notNull(),
	syncedAt: timestamp("synced_at", { withTimezone: true, mode: "date" }).defaultNow().notNull(),
}, (table) => [
	uniqueIndex("user_emails_user_email_key").using("btree", sql`user_id`, sql`lower(email)`),
	foreignKey({
			columns: [table.userId],
			foreignColumns: [users.id],
			name: "user_emails_user_id_fkey"
		}).onDelete("cascade"),
]);

export const users = pgTable("users", {
	id: uuid().default(sql`uuidv7()`).primaryKey().notNull(),
	name: text().notNull(),
	email: text().notNull(),
	emailVerified: boolean("email_verified").default(false).notNull(),
	image: text(),
	// You can use { mode: "bigint" } if numbers are exceeding js number limitations
	githubId: bigint("github_id", { mode: "number" }),
	login: text(),
	isPlatformAdmin: boolean("is_platform_admin").default(false).notNull(),
	createdAt: timestamp("created_at", { withTimezone: true, mode: "date" }).defaultNow().notNull(),
	updatedAt: timestamp("updated_at", { withTimezone: true, mode: "date" }).defaultNow().notNull(),
}, (table) => [
	index("users_login_idx").using("btree", sql`lower(login)`),
	unique("users_email_key").on(table.email),
	unique("users_github_id_key").on(table.githubId),
]);

export const verifications = pgTable("verifications", {
	id: uuid().default(sql`uuidv7()`).primaryKey().notNull(),
	identifier: text().notNull(),
	value: text().notNull(),
	expiresAt: timestamp("expires_at", { withTimezone: true, mode: "date" }).notNull(),
	createdAt: timestamp("created_at", { withTimezone: true, mode: "date" }).defaultNow().notNull(),
	updatedAt: timestamp("updated_at", { withTimezone: true, mode: "date" }).defaultNow().notNull(),
}, (table) => [
	index("verifications_identifier_idx").using("btree", table.identifier.asc().nullsLast().op("text_ops")),
]);
