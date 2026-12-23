import { relations } from "drizzle-orm/relations";
import { accessRules, accounts, appRuntimeEvents, apps, auditLog, backups, bucketLinks, buckets, buildLogLines, builds, cfAccounts, changeRequests, configSources, crateRequests, crateResults, databaseLinks, databases, dbAccessWindows, dbDumpChunks, dbDumps, dbLogins, dbRequests, dbResults, deploymentLogLines, deployments, domains, envVars, githubInstallations, githubRepos, jobs, memberships, obsRequests, obsResults, projectBackupTargets, projectInvites, projects, releaseLogLines, releaseRuns, releaseSnapshots, restoreRequests, sessions, systemBackupSettings, systemBackups, userEmails, users } from "./schema";

export const accessRulesRelations = relations(accessRules, ({one}) => ({
	user: one(users, {
		fields: [accessRules.createdBy],
		references: [users.id]
	})
}));

export const accountsRelations = relations(accounts, ({one}) => ({
	user: one(users, {
		fields: [accounts.userId],
		references: [users.id]
	})
}));

export const appRuntimeEventsRelations = relations(appRuntimeEvents, ({one}) => ({
	app: one(apps, {
		fields: [appRuntimeEvents.projectId],
		references: [apps.id]
	}),
	database: one(databases, {
		fields: [appRuntimeEvents.projectId],
		references: [databases.id]
	})
}));

export const appsRelations = relations(apps, ({one, many}) => ({
	appRuntimeEvents: many(appRuntimeEvents),
	bucketLinks: many(bucketLinks),
	buckets: many(buckets),
	builds: many(builds),
	changeRequests: many(changeRequests),
	configSource: one(configSources, {
		fields: [apps.projectId],
		references: [configSources.id]
	}),
	databaseLinks: many(databaseLinks),
	databases: many(databases),
	deployment: one(deployments, {
		fields: [apps.currentDeploymentId],
		references: [deployments.id],
		relationName: "apps_currentDeploymentId_deployments_id"
	}),
	deployments: many(deployments, {
		relationName: "deployments_appId_apps_id"
	}),
	domains_appId: many(domains, {
		relationName: "domains_appId_apps_id"
	}),
	envVars: many(envVars),
	githubRepo: one(githubRepos, {
		fields: [apps.repoId],
		references: [githubRepos.repoId]
	}),
	obsRequests: many(obsRequests),
	project: one(projects, {
		fields: [apps.projectId],
		references: [projects.id]
	}),
	releaseRuns: many(releaseRuns),
	releaseSnapshots: many(releaseSnapshots),
	user: one(users, {
		fields: [apps.createdBy],
		references: [users.id]
	})
}));

export const auditLogRelations = relations(auditLog, ({one}) => ({
	project: one(projects, {
		fields: [auditLog.projectId],
		references: [projects.id]
	}),
	user: one(users, {
		fields: [auditLog.actorId],
		references: [users.id]
	})
}));

export const backupsRelations = relations(backups, ({one, many}) => ({
	project: one(projects, {
		fields: [backups.projectId],
		references: [projects.id]
	}),
	restoreRequests: many(restoreRequests),
	user: one(users, {
		fields: [backups.requestedBy],
		references: [users.id]
	})
}));

export const bucketLinksRelations = relations(bucketLinks, ({one}) => ({
	app: one(apps, {
		fields: [bucketLinks.appId],
		references: [apps.id]
	}),
	bucket: one(buckets, {
		fields: [bucketLinks.bucketId],
		references: [buckets.id]
	}),
	user: one(users, {
		fields: [bucketLinks.createdBy],
		references: [users.id]
	})
}));

export const bucketsRelations = relations(buckets, ({one, many}) => ({
	app: one(apps, {
		fields: [buckets.sourceAppId],
		references: [apps.id]
	}),
	bucketLinks: many(bucketLinks),
	crateRequests: many(crateRequests),
	project: one(projects, {
		fields: [buckets.projectId],
		references: [projects.id]
	}),
	user: one(users, {
		fields: [buckets.createdBy],
		references: [users.id]
	})
}));

export const buildLogLinesRelations = relations(buildLogLines, ({one}) => ({
	build: one(builds, {
		fields: [buildLogLines.buildId],
		references: [builds.id]
	})
}));

export const buildsRelations = relations(builds, ({one, many}) => ({
	app: one(apps, {
		fields: [builds.appId],
		references: [apps.id]
	}),
	buildLogLines: many(buildLogLines),
	changeRequest: one(changeRequests, {
		fields: [builds.changeRequestId],
		references: [changeRequests.id]
	}),
	deployments: many(deployments),
	user_cancelRequestedBy: one(users, {
		fields: [builds.cancelRequestedBy],
		references: [users.id],
		relationName: "builds_cancelRequestedBy_users_id"
	}),
	user_requestedBy: one(users, {
		fields: [builds.requestedBy],
		references: [users.id],
		relationName: "builds_requestedBy_users_id"
	})
}));

export const cfAccountsRelations = relations(cfAccounts, ({one, many}) => ({
	domains: many(domains),
	project: one(projects, {
		fields: [cfAccounts.projectId],
		references: [projects.id]
	}),
	user: one(users, {
		fields: [cfAccounts.createdBy],
		references: [users.id]
	})
}));

export const changeRequestsRelations = relations(changeRequests, ({one, many}) => ({
	app: one(apps, {
		fields: [changeRequests.projectId],
		references: [apps.id]
	}),
	builds: many(builds),
	configSource: one(configSources, {
		fields: [changeRequests.projectId],
		references: [configSources.id]
	}),
	deployment: one(deployments, {
		fields: [changeRequests.appId],
		references: [deployments.id],
		relationName: "changeRequests_appId_deployments_id"
	}),
	deployments: many(deployments, {
		relationName: "deployments_changeRequestId_changeRequests_id"
	}),
	githubRepo: one(githubRepos, {
		fields: [changeRequests.repoId],
		references: [githubRepos.repoId]
	}),
	project: one(projects, {
		fields: [changeRequests.projectId],
		references: [projects.id]
	}),
	releaseRuns: many(releaseRuns),
	releaseSnapshot: one(releaseSnapshots, {
		fields: [changeRequests.appId],
		references: [releaseSnapshots.id]
	}),
	user_decidedBy: one(users, {
		fields: [changeRequests.decidedBy],
		references: [users.id],
		relationName: "changeRequests_decidedBy_users_id"
	}),
	user_requestedBy: one(users, {
		fields: [changeRequests.requestedBy],
		references: [users.id],
		relationName: "changeRequests_requestedBy_users_id"
	})
}));

export const configSourcesRelations = relations(configSources, ({one, many}) => ({
	apps: many(apps),
	changeRequests: many(changeRequests),
	databaseLinks: many(databaseLinks),
	githubRepo: one(githubRepos, {
		fields: [configSources.repoId],
		references: [githubRepos.repoId]
	}),
	project: one(projects, {
		fields: [configSources.projectId],
		references: [projects.id]
	}),
	user: one(users, {
		fields: [configSources.connectedBy],
		references: [users.id]
	})
}));

export const crateRequestsRelations = relations(crateRequests, ({one, many}) => ({
	bucket: one(buckets, {
		fields: [crateRequests.projectId],
		references: [buckets.id]
	}),
	crateResults: many(crateResults),
	user: one(users, {
		fields: [crateRequests.userId],
		references: [users.id]
	})
}));

export const crateResultsRelations = relations(crateResults, ({one}) => ({
	crateRequest: one(crateRequests, {
		fields: [crateResults.requestId],
		references: [crateRequests.id]
	})
}));

export const databaseLinksRelations = relations(databaseLinks, ({one}) => ({
	app: one(apps, {
		fields: [databaseLinks.appId],
		references: [apps.id]
	}),
	configSource: one(configSources, {
		fields: [databaseLinks.projectId],
		references: [configSources.id]
	}),
	database: one(databases, {
		fields: [databaseLinks.databaseId],
		references: [databases.id]
	}),
	user: one(users, {
		fields: [databaseLinks.createdBy],
		references: [users.id]
	})
}));

export const databasesRelations = relations(databases, ({one, many}) => ({
	app: one(apps, {
		fields: [databases.sourceAppId],
		references: [apps.id]
	}),
	appRuntimeEvents: many(appRuntimeEvents),
	databaseLinks: many(databaseLinks),
	dbDumps: many(dbDumps),
	dbLogins: many(dbLogins),
	dbRequests: many(dbRequests),
	obsRequests: many(obsRequests),
	project: one(projects, {
		fields: [databases.projectId],
		references: [projects.id]
	}),
	releaseSnapshots: many(releaseSnapshots),
	user: one(users, {
		fields: [databases.createdBy],
		references: [users.id]
	})
}));

export const dbAccessWindowsRelations = relations(dbAccessWindows, ({one}) => ({
	dbLogin: one(dbLogins, {
		fields: [dbAccessWindows.loginId],
		references: [dbLogins.id]
	}),
	user: one(users, {
		fields: [dbAccessWindows.closedBy],
		references: [users.id]
	})
}));

export const dbDumpChunksRelations = relations(dbDumpChunks, ({one}) => ({
	dbDump: one(dbDumps, {
		fields: [dbDumpChunks.dumpId],
		references: [dbDumps.id]
	})
}));

export const dbDumpsRelations = relations(dbDumps, ({one, many}) => ({
	database: one(databases, {
		fields: [dbDumps.projectId],
		references: [databases.id]
	}),
	dbDumpChunks: many(dbDumpChunks),
	user: one(users, {
		fields: [dbDumps.userId],
		references: [users.id]
	})
}));

export const dbLoginsRelations = relations(dbLogins, ({one, many}) => ({
	database: one(databases, {
		fields: [dbLogins.databaseId],
		references: [databases.id]
	}),
	dbAccessWindows: many(dbAccessWindows),
	user_revokedBy: one(users, {
		fields: [dbLogins.revokedBy],
		references: [users.id],
		relationName: "dbLogins_revokedBy_users_id"
	}),
	user_userId: one(users, {
		fields: [dbLogins.userId],
		references: [users.id],
		relationName: "dbLogins_userId_users_id"
	})
}));

export const dbRequestsRelations = relations(dbRequests, ({one, many}) => ({
	database: one(databases, {
		fields: [dbRequests.projectId],
		references: [databases.id]
	}),
	dbResults: many(dbResults),
	user: one(users, {
		fields: [dbRequests.userId],
		references: [users.id]
	})
}));

export const dbResultsRelations = relations(dbResults, ({one}) => ({
	dbRequest: one(dbRequests, {
		fields: [dbResults.requestId],
		references: [dbRequests.id]
	})
}));

export const deploymentLogLinesRelations = relations(deploymentLogLines, ({one}) => ({
	deployment: one(deployments, {
		fields: [deploymentLogLines.deploymentId],
		references: [deployments.id]
	})
}));

export const deploymentsRelations = relations(deployments, ({one, many}) => ({
	app: one(apps, {
		fields: [deployments.appId],
		references: [apps.id],
		relationName: "deployments_appId_apps_id"
	}),
	apps: many(apps, {
		relationName: "apps_currentDeploymentId_deployments_id"
	}),
	build: one(builds, {
		fields: [deployments.buildId],
		references: [builds.id]
	}),
	changeRequest: one(changeRequests, {
		fields: [deployments.changeRequestId],
		references: [changeRequests.id],
		relationName: "deployments_changeRequestId_changeRequests_id"
	}),
	changeRequests: many(changeRequests, {
		relationName: "changeRequests_appId_deployments_id"
	}),
	deploymentLogLines: many(deploymentLogLines),
	releaseRuns: many(releaseRuns),
	user: one(users, {
		fields: [deployments.requestedBy],
		references: [users.id]
	})
}));

export const domainsRelations = relations(domains, ({one}) => ({
	app_appId: one(apps, {
		fields: [domains.appId],
		references: [apps.id],
		relationName: "domains_appId_apps_id"
	}),
	cfAccount: one(cfAccounts, {
		fields: [domains.projectId],
		references: [cfAccounts.id]
	}),
	user: one(users, {
		fields: [domains.createdBy],
		references: [users.id]
	})
}));

export const envVarsRelations = relations(envVars, ({one}) => ({
	app: one(apps, {
		fields: [envVars.projectId],
		references: [apps.id]
	}),
	project: one(projects, {
		fields: [envVars.projectId],
		references: [projects.id]
	}),
	user: one(users, {
		fields: [envVars.createdBy],
		references: [users.id]
	})
}));

export const githubInstallationsRelations = relations(githubInstallations, ({many}) => ({
	githubRepos: many(githubRepos)
}));

export const githubReposRelations = relations(githubRepos, ({one, many}) => ({
	apps: many(apps),
	changeRequests: many(changeRequests),
	configSources: many(configSources),
	githubInstallation: one(githubInstallations, {
		fields: [githubRepos.installationId],
		references: [githubInstallations.installationId]
	})
}));

export const jobsRelations = relations(jobs, ({one}) => ({
	project: one(projects, {
		fields: [jobs.projectId],
		references: [projects.id]
	}),
	user: one(users, {
		fields: [jobs.requestedBy],
		references: [users.id]
	})
}));

export const membershipsRelations = relations(memberships, ({one}) => ({
	project: one(projects, {
		fields: [memberships.projectId],
		references: [projects.id]
	}),
	user: one(users, {
		fields: [memberships.userId],
		references: [users.id]
	})
}));

export const obsRequestsRelations = relations(obsRequests, ({one, many}) => ({
	app: one(apps, {
		fields: [obsRequests.projectId],
		references: [apps.id]
	}),
	database: one(databases, {
		fields: [obsRequests.projectId],
		references: [databases.id]
	}),
	obsResults: many(obsResults),
	user: one(users, {
		fields: [obsRequests.userId],
		references: [users.id]
	})
}));

export const obsResultsRelations = relations(obsResults, ({one}) => ({
	obsRequest: one(obsRequests, {
		fields: [obsResults.requestId],
		references: [obsRequests.id]
	})
}));

export const projectBackupTargetsRelations = relations(projectBackupTargets, ({one}) => ({
	project: one(projects, {
		fields: [projectBackupTargets.projectId],
		references: [projects.id]
	}),
	user: one(users, {
		fields: [projectBackupTargets.updatedBy],
		references: [users.id]
	})
}));

export const projectInvitesRelations = relations(projectInvites, ({one}) => ({
	project: one(projects, {
		fields: [projectInvites.projectId],
		references: [projects.id]
	}),
	user: one(users, {
		fields: [projectInvites.invitedBy],
		references: [users.id]
	})
}));

export const projectsRelations = relations(projects, ({one, many}) => ({
	apps: many(apps),
	auditLogs: many(auditLog),
	backups: many(backups),
	buckets: many(buckets),
	cfAccounts: many(cfAccounts),
	changeRequests: many(changeRequests),
	configSources: many(configSources),
	databases: many(databases),
	envVars: many(envVars),
	jobs: many(jobs),
	memberships: many(memberships),
	projectBackupTargets: many(projectBackupTargets),
	projectInvites: many(projectInvites),
	restoreRequests: many(restoreRequests),
	user: one(users, {
		fields: [projects.createdBy],
		references: [users.id]
	})
}));

export const releaseLogLinesRelations = relations(releaseLogLines, ({one}) => ({
	releaseRun: one(releaseRuns, {
		fields: [releaseLogLines.runId],
		references: [releaseRuns.id]
	})
}));

export const releaseRunsRelations = relations(releaseRuns, ({one, many}) => ({
	app: one(apps, {
		fields: [releaseRuns.appId],
		references: [apps.id]
	}),
	changeRequest: one(changeRequests, {
		fields: [releaseRuns.changeRequestId],
		references: [changeRequests.id]
	}),
	deployment: one(deployments, {
		fields: [releaseRuns.appId],
		references: [deployments.id]
	}),
	releaseLogLines: many(releaseLogLines),
	releaseSnapshot: one(releaseSnapshots, {
		fields: [releaseRuns.appId],
		references: [releaseSnapshots.id],
		relationName: "releaseRuns_appId_releaseSnapshots_id"
	}),
	releaseSnapshots: many(releaseSnapshots, {
		relationName: "releaseSnapshots_appId_releaseRuns_id"
	}),
	user: one(users, {
		fields: [releaseRuns.requestedBy],
		references: [users.id]
	})
}));

export const releaseSnapshotsRelations = relations(releaseSnapshots, ({one, many}) => ({
	app: one(apps, {
		fields: [releaseSnapshots.appId],
		references: [apps.id]
	}),
	changeRequests: many(changeRequests),
	database: one(databases, {
		fields: [releaseSnapshots.databaseId],
		references: [databases.id]
	}),
	releaseRun: one(releaseRuns, {
		fields: [releaseSnapshots.appId],
		references: [releaseRuns.id],
		relationName: "releaseSnapshots_appId_releaseRuns_id"
	}),
	releaseRuns: many(releaseRuns, {
		relationName: "releaseRuns_appId_releaseSnapshots_id"
	})
}));

export const restoreRequestsRelations = relations(restoreRequests, ({one}) => ({
	backup: one(backups, {
		fields: [restoreRequests.backupId],
		references: [backups.id]
	}),
	project: one(projects, {
		fields: [restoreRequests.projectId],
		references: [projects.id]
	}),
	user: one(users, {
		fields: [restoreRequests.userId],
		references: [users.id]
	})
}));

export const sessionsRelations = relations(sessions, ({one}) => ({
	user: one(users, {
		fields: [sessions.userId],
		references: [users.id]
	})
}));

export const systemBackupSettingsRelations = relations(systemBackupSettings, ({one}) => ({
	user: one(users, {
		fields: [systemBackupSettings.updatedBy],
		references: [users.id]
	})
}));

export const systemBackupsRelations = relations(systemBackups, ({one}) => ({
	user: one(users, {
		fields: [systemBackups.requestedBy],
		references: [users.id]
	})
}));

export const userEmailsRelations = relations(userEmails, ({one}) => ({
	user: one(users, {
		fields: [userEmails.userId],
		references: [users.id]
	})
}));

export const usersRelations = relations(users, ({many}) => ({
	accessRules: many(accessRules),
	accounts: many(accounts),
	apps: many(apps),
	auditLogs: many(auditLog),
	backups: many(backups),
	bucketLinks: many(bucketLinks),
	buckets: many(buckets),
	builds_cancelRequestedBy: many(builds, {
		relationName: "builds_cancelRequestedBy_users_id"
	}),
	builds_requestedBy: many(builds, {
		relationName: "builds_requestedBy_users_id"
	}),
	cfAccounts: many(cfAccounts),
	changeRequests_decidedBy: many(changeRequests, {
		relationName: "changeRequests_decidedBy_users_id"
	}),
	changeRequests_requestedBy: many(changeRequests, {
		relationName: "changeRequests_requestedBy_users_id"
	}),
	configSources: many(configSources),
	crateRequests: many(crateRequests),
	databaseLinks: many(databaseLinks),
	databases: many(databases),
	dbAccessWindows: many(dbAccessWindows),
	dbDumps: many(dbDumps),
	dbLogins_revokedBy: many(dbLogins, {
		relationName: "dbLogins_revokedBy_users_id"
	}),
	dbLogins_userId: many(dbLogins, {
		relationName: "dbLogins_userId_users_id"
	}),
	dbRequests: many(dbRequests),
	deployments: many(deployments),
	domains: many(domains),
	envVars: many(envVars),
	jobs: many(jobs),
	memberships: many(memberships),
	obsRequests: many(obsRequests),
	projectBackupTargets: many(projectBackupTargets),
	projectInvites: many(projectInvites),
	projects: many(projects),
	releaseRuns: many(releaseRuns),
	restoreRequests: many(restoreRequests),
	sessions: many(sessions),
	systemBackupSettings: many(systemBackupSettings),
	systemBackups: many(systemBackups),
	userEmails: many(userEmails)
}));