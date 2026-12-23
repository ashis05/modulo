import { Link } from "@tanstack/react-router";
import { CodeBlock } from "../../components/CodeBlock";
import { Banner, Table } from "../../components/ui";

// A tutorial for the repo config file. Static text, no API calls: every signed-in user may read it.
// The facts come from agent/internal/moduloyml (parser), agent/internal/dbmgr/yml.go (what a build does)
// and contracts/databases.go (limits and offered versions). Keep them in step.

const MINIMAL = `version: 1
databases:
  postgres:
`;

const FULL = `version: 1                # optional; the only value is 1

databases:                # at most 4 entries
  # Shorthand: the key is the engine, the value is the major version.
  postgres: 18            # a Postgres 18 database named "postgres"
                          # linked as DATABASE_URL

  # Long form: any name you like, with type, version and env.
  cache:
    type: redis           # postgres or redis (required in this form)
    version: 7            # optional; the default is used when left out
    env: CACHE_URL        # optional; REDIS_URL / DATABASE_URL by default
`;

const RECIPE_PG = `version: 1
databases:
  postgres:
`;

const RECIPE_TWO = `version: 1
databases:
  postgres:             # DATABASE_URL
  redis:                # REDIS_URL
`;

const RECIPE_NAMED = `version: 1
databases:
  main:
    type: postgres
    version: 17
  reports:
    type: postgres
    env: REPORTS_DATABASE_URL
`;

const RECIPE_MONO = `# apps/api/modulo.yml  (the app's root directory is apps/api)
version: 1
databases:
  postgres:
`;

const V2_EXAMPLE = `version: 2

apps:
  shop-web:
    root: apps/web          # default "."
    port: 3000              # default 8080
    health: /healthz        # leave out for a plain TCP check
    memory: 512             # MB
    databases: [main, cache]

  shop-api:
    root: apps/api
    health_timeout: 120     # seconds
    cpu: 1000               # thousandths of a core
    read_only: true
    databases: [main]

databases:
  main: { type: postgres, version: 18, env: DATABASE_URL }
  cache: { type: redis, env: CACHE_URL }
`;

const V2_FIELDS: { key: string; type: string; def: string; note: string }[] = [
  {
    key: "version",
    type: "number",
    def: "none",
    note: "Must be 2. Without it the file is read as version 1.",
  },
  {
    key: "apps",
    type: "mapping",
    def: "none",
    note: "The apps of this repository, by name. At most 8.",
  },
  {
    key: "apps.<name>",
    type: "mapping, or empty",
    def: "",
    note: "The name is the app's slug: lowercase letters, digits and single dashes, up to 40 characters. A few names are reserved (modulo, edge, www, api, s3 and anything starting with dbg-). An empty entry is an app with every setting left to the panel.",
  },
  {
    key: "<app>.root",
    type: "path",
    def: ".",
    note: "Folder of the app in the repository. A plain relative path: letters, digits, . _ - and /, no .. and no leading slash.",
  },
  { key: "<app>.port", type: "number", def: "8080", note: "1 to 65535." },
  {
    key: "<app>.health",
    type: "path",
    def: "TCP check",
    note: "A path starting with /, such as /healthz. Left out, Modulo only checks that the port accepts connections.",
  },
  { key: "<app>.health_timeout", type: "seconds", def: "60", note: "10 to 300." },
  { key: "<app>.memory", type: "MB", def: "256", note: "64 to 4096." },
  {
    key: "<app>.cpu",
    type: "thousandths of a core",
    def: "500",
    note: "100 to 4000. 1000 is one full core.",
  },
  {
    key: "<app>.read_only",
    type: "true or false",
    def: "true",
    note: "Read-only root filesystem.",
  },
  {
    key: "<app>.release",
    type: "one line of shell",
    def: "none",
    note: "Run once per deploy, before the new version starts (for example npx prisma migrate deploy). Up to 1024 characters, no control characters. A failure keeps the old version serving. See the Migrations guide.",
  },
  {
    key: "<app>.release_timeout",
    type: "seconds",
    def: "600",
    note: "30 to 1800. Applies to the release command.",
  },
  {
    key: "<app>.rollback",
    type: "one line of shell",
    def: "none",
    note: 'Run by "Undo last migration", in the live version\'s image. Same limits as release.',
  },
  {
    key: "<app>.databases",
    type: "list of names",
    def: "none",
    note: "Names from the databases section below. Each must be declared. An app cannot link two databases that use the same variable name.",
  },
  {
    key: "databases",
    type: "mapping",
    def: "none",
    note: "Same rules as version 1 (see below), shorthand included. At most 4.",
  },
  {
    key: "<app>.crates",
    type: "list of names",
    def: "none",
    note: "Names from the crates section below. Each must be declared. An app that lists more than one crate needs an env_prefix on each. See the Crates guide.",
  },
  {
    key: "crates",
    type: "mapping",
    def: "none",
    note: "Storage crates for the project, by name (the same pattern as database names). At most 5. Only quota_mb and env_prefix are accepted; a crate that already exists keeps its panel values.",
  },
  {
    key: "crates.<name>.quota_mb",
    type: "number",
    def: "5120",
    note: "100 to 10240. Only used when the crate is created.",
  },
  {
    key: "crates.<name>.env_prefix",
    type: "text",
    def: "S3_",
    note: "Capital letters, digits and underscores, ending in an underscore, such as UPLOADS_S3_. The six variables are named with it. Not MODULO_.",
  },
];

const V2_CHANGES: { change: string; what: string }[] = [
  {
    change: "An app is in the file and not in the project",
    what: "It is created and built. If an app with that name already exists in this project for this repository and branch, it is adopted: the file takes over the keys it writes, then the app is built.",
  },
  {
    change: "An app name is used somewhere else",
    what: 'The file is refused with a "name taken" message. Nothing is applied. Modulo does not say where the name is used.',
  },
  {
    change: "A key you wrote has a different value",
    what: "The app is updated. If root changed it is built again, otherwise it is redeployed.",
  },
  {
    change: "A key is removed from the file",
    what: "The app keeps its current value. The field becomes editable in the panel again.",
  },
  {
    change: "An app is removed from the file",
    what: "On an admin's push the app is deleted, automatically. In a member's request, the admin who approves types the app's name to delete it, or keeps it and manages it in the panel.",
  },
  {
    change: "A database is new",
    what: "It is created, within the usual limits, and linked to the apps that list it.",
  },
  {
    change: "An app lists a database it was not linked to",
    what: "The link is added.",
  },
  {
    change: "An app stops listing a database",
    what: "The link stays. You can change it in the panel again. The database is never touched.",
  },
  {
    change: "A database's version differs from the file",
    what: "Nothing. Modulo does not upgrade databases. A different type is an error.",
  },
  {
    change: "The file is missing or invalid",
    what: "Nothing is removed and nothing is built. The problems are shown on the project.",
  },
];

const V2_ERRORS: { msg: string; fix: string }[] = [
  {
    msg: "`env`: environment variables are not set in modulo.yml",
    fix: "Remove the key. Set environment variables on the app's Environment page. Same for domains.",
  },
  {
    msg: "unknown key `x` in app `name`",
    fix: "An app accepts only root, port, health, health_timeout, memory, cpu, read_only, release, release_timeout, rollback and databases.",
  },
  {
    msg: "app `name`: database `x` is not declared under `databases`",
    fix: "Add the database under databases, or fix the name.",
  },
  {
    msg: "app `name`: port must be a whole number from 1 to 65535",
    fix: "Use a number in range, or remove the line.",
  },
  {
    msg: "at most 8 apps are allowed",
    fix: "Split the repository, or remove an app.",
  },
  {
    msg: "file is larger than 16 KiB",
    fix: "Keep the file small. It has at most 256 values and 5 levels of nesting.",
  },
];

const FIELDS: { key: string; type: string; def: string; note: string }[] = [
  {
    key: "version",
    type: "number",
    def: "1",
    note: "Schema version. Only 1 exists. A higher number fails with an update-Modulo message.",
  },
  {
    key: "databases",
    type: "mapping",
    def: "none",
    note: "Databases the app needs, by name. Empty or missing means none. At most 4.",
  },
  {
    key: "databases.<name>",
    type: "version number, empty, or mapping",
    def: "",
    note: "The name is the database's name in the project: lowercase letters, digits and single dashes, starts with a letter, up to 30 characters; a few prefixes are reserved. A name that already exists in the project is reused, not duplicated.",
  },
  {
    key: "<name>.type",
    type: "postgres | redis",
    def: "none",
    note: "Required in the long form. In the shorthand the key itself must be postgres or redis.",
  },
  {
    key: "<name>.version",
    type: "major number",
    def: "Postgres 18, Redis 7",
    note: "Offered: Postgres 18 and 17, Redis 7 and 8.",
  },
  {
    key: "<name>.env",
    type: "variable name",
    def: "DATABASE_URL (Postgres), REDIS_URL (Redis)",
    note: "The environment variable that receives the connection URL. A-Z, 0-9 and _, up to 128 characters.",
  },
];

const LIMITS: { what: string; value: string }[] = [
  { what: "File size", value: "8 KiB" },
  { what: "Values in the file", value: "64" },
  { what: "Nesting depth", value: "4 levels" },
  { what: "Length of one value", value: "128 bytes" },
  { what: "Databases in one file", value: "4" },
  { what: "New databases in one build", value: "2" },
  { what: "Databases the file may create in a project, per 24 hours", value: "4" },
  {
    what: "Databases in a project, whatever way they were made",
    value: "4 (12 on the whole platform)",
  },
];

const ERRORS: { msg: string; fix: string }[] = [
  {
    msg: "invalid YAML",
    fix: "The file does not parse. Check indentation (spaces, not tabs) and the line number in the message.",
  },
  {
    msg: "unknown key `x`. modulo.yml cannot set ports, volumes, privileges or networks",
    fix: "Only version and databases exist at the top level. Remove the key.",
  },
  {
    msg: "unknown key `x` in database `name`. Only type, version and env are allowed",
    fix: "Remove the extra key from that database.",
  },
  {
    msg: "database `name`: the only engines are postgres and redis",
    fix: "A short entry like `name: 17` only works for postgres and redis. For any other name use the long form with type.",
  },
  {
    msg: "database `name` is missing `type`",
    fix: "Add `type: postgres` or `type: redis`.",
  },
  {
    msg: "postgres version 15 is not offered (offered: 18, 17)",
    fix: "Pick one of the offered major versions, or leave version out.",
  },
  {
    msg: "env `X` is reserved",
    fix: "PORT, HOSTNAME, PATH, HOME, LD_PRELOAD, LD_LIBRARY_PATH, NODE_OPTIONS and anything starting with MODULO_ are taken. Choose another name.",
  },
  {
    msg: "variable X is already used by database `name`",
    fix: "Two databases in the file want the same variable. Give one of them its own env.",
  },
  {
    msg: "An environment variable named X already exists for this app",
    fix: "Pick another name with env, or delete the variable on the app's Environment page.",
  },
  {
    msg: "asks for `name` as Redis but it already exists as Postgres",
    fix: "Rename the entry, or delete the old database on the Databases page.",
  },
  {
    msg: "Database `name` is being deleted / is in an error state",
    fix: "Wait for the delete to finish, or retry or delete it on the Databases page. Then push again.",
  },
  {
    msg: "would create 3 new databases in one build; the limit is 2",
    fix: "Declare fewer now and add the rest in a later push.",
  },
  {
    msg: "has already created N databases in this project in the last 24 hours",
    fix: "Wait, or create the database on the Databases page.",
  },
  {
    msg: "The person who started this build may not create (or link) databases here",
    fix: "A manual build needs the developer role. A push has no person, so the limits apply instead.",
  },
  {
    msg: "could not create `name`: ... reached",
    fix: "A project or platform quota is full. Free space on the Databases page, then push again.",
  },
  {
    msg: "file is larger than 8 KiB / aliases are not allowed / more than one YAML document",
    fix: "Keep it small and plain: one document, no anchors, aliases, tags or merge keys.",
  },
];

export function ModuloYml() {
  return (
    <>
      <section aria-labelledby="d-what">
        <h2 id="d-what">What it is</h2>
        <p>
          <code>modulo.yml</code> describes a repository: the apps in it and the databases they use.
          Commit it to the repository. When you push, Modulo makes the project match the file.
        </p>
        <p>
          There are two versions. <b>Version 2</b> sits at the repository root and can declare
          several apps and databases. <b>Version 1</b> sits in one app's root directory and only
          declares databases. Both keep working. See{" "}
          <a href="#d-v1" className="link">
            Version 1 files
          </a>
          .
        </p>
        <Banner tone="info">
          Environment variables and custom domains are not in the file. Set them in the panel.
          Databases are never deleted by the file.
        </Banner>
      </section>

      <section aria-labelledby="d-connect">
        <h2 id="d-connect">Connect a repository</h2>
        <p>
          Version 2 is only read for a repository you have connected. On the project's Overview,
          choose <b>Connect a repo</b>, pick the repository and the branch to follow (usually the
          production branch), and save. A repository feeds one project. After that, every push to
          that branch reads <code>modulo.yml</code> from the repository root.
        </p>
        <p>
          In a repository that is not connected, a version 2 file is ignored and the build log says
          so.
        </p>
      </section>

      <section aria-labelledby="d-approvals">
        <h2 id="d-approvals">Who needs approval</h2>
        <ul>
          <li>
            <b>Project admins and owners</b> push directly. Their push applies at once, file changes
            included. Nothing to approve.
          </li>
          <li>
            <b>Everyone else</b> (developers, viewers and people Modulo cannot identify) counts as a
            member here. Their push makes a request that waits on the project's <b>Approvals</b>{" "}
            page until a project admin approves it. Nothing is built or changed before that.
          </li>
          <li>A pusher Modulo cannot identify counts as a member.</li>
          <li>
            If an admin pushes or merges on top of commits a member made, those commits apply too.
          </li>
          <li>
            A newer push replaces a request that is still waiting. A request that was approved after
            the file changed again is refused, and the admin sees the new plan.
          </li>
        </ul>
        <Banner tone="bad">
          A push made with a write deploy key can count as a push by a project admin. It can then
          deploy, and create or delete apps, with no approval. Use read-only deploy keys where
          possible, and give write keys only to people and scripts you would trust as an admin.
          Read-only keys cannot push.
        </Banner>
        <p>
          A developer's manual build, redeploy or rollback waits for approval in the same way.
          Viewers cannot request these.
        </p>
        <Banner tone="bad">
          An admin's push applies the whole file on that branch, including a removal that a member's
          earlier commit made. If a member's commit removes an app from <code>modulo.yml</code>, the
          next admin push to that branch deletes the app and its environment variables, even if that
          push is about something else. Databases are never deleted.
        </Banner>
        <p>
          Approval covers code and configuration: what gets built and deployed, and the settings in{" "}
          <code>modulo.yml</code>. It does <b>not</b> cover environment variables. Developers can
          edit those on the app's Environment page without approval, and the next deployment uses
          them.
        </p>
      </section>

      <section aria-labelledby="d-v2">
        <h2 id="d-v2">A full example (version 2)</h2>
        <p>Two apps and a database each, in one file at the repository root.</p>
        <CodeBlock code={V2_EXAMPLE} label="a version 2 modulo.yml" />
        <p>
          Only the keys you write belong to the file. A key you leave out keeps its default, and you
          can still change it in the panel.
        </p>
      </section>

      <section aria-labelledby="d-v2-ref">
        <h2 id="d-v2-ref">Key reference (version 2)</h2>
        <Table cols={["Key", "Type", "Default", "Notes"]} label="version 2 keys" stack>
          {V2_FIELDS.map((f) => (
            <tr key={f.key}>
              <td>
                <code>{f.key}</code>
              </td>
              <td>{f.type}</td>
              <td>{f.def || "none"}</td>
              <td>{f.note}</td>
            </tr>
          ))}
        </Table>
        <Banner tone="bad">
          Renaming an app in the file counts as removing the old app and adding a new one. The old
          app is deleted (or kept, if a member's request is approved that way) and its environment
          variables and custom domains are lost. The new app starts empty. To keep them, do not
          rename the app in the file.
        </Banner>
        <Banner tone="bad">
          If a member's commit removes an app from <code>modulo.yml</code>, the next push by an
          admin to that branch deletes the app and its environment variables, even if that push is
          about something else. Databases are never deleted by the file. Look at{" "}
          <code>modulo.yml</code> in a member's commits before you push on top of them.
        </Banner>
        <p>
          Limits: 16 KiB, 8 apps, 4 databases, 5 levels of nesting, 256 values. The file must be
          plain YAML: one document, unique keys, no anchors, aliases, tags or merge keys. Unknown
          keys are an error. It cannot set port mappings, mounts, privileges or networks.
        </p>
      </section>

      <section aria-labelledby="d-v2-apply">
        <h2 id="d-v2-apply">What each change does</h2>
        <p>
          Modulo works out a list of changes from the file. For a member's push you see the list on
          the Approvals page before you approve it. For an admin's push the same list is applied
          straight away.
        </p>
        <Table cols={["When", "What happens"]} label="what each change does" stack>
          {V2_CHANGES.map((c) => (
            <tr key={c.change}>
              <td>{c.change}</td>
              <td>{c.what}</td>
            </tr>
          ))}
        </Table>
        <p>
          Everything in one push is applied together or not at all. An approval is for the exact
          list the admin saw: if the file or the project changed since, the approval is refused and
          the admin looks again.
        </p>
      </section>

      <section aria-labelledby="d-v2-never">
        <h2 id="d-v2-never">What the file cannot do</h2>
        <ul>
          <li>Set environment variables or custom domains. Both are panel-only.</li>
          <li>Delete a database, downgrade or upgrade one, or move it between projects.</li>
          <li>Remove anything when the file is missing or invalid.</li>
          <li>Publish ports, mount volumes, add capabilities, or join other networks.</li>
          <li>Change the CPU, memory or disk limits of a database.</li>
        </ul>
      </section>

      <section aria-labelledby="d-v2-errors">
        <h2 id="d-v2-errors">Errors (version 2)</h2>
        <p>
          A problem in the file stops everything: nothing is built or changed. The project shows the
          problems with line numbers (up to 10). Fix the file and push again. Database errors use
          the same messages as version 1, below.
        </p>
        <Table cols={["Message", "What to do"]} label="version 2 errors" stack>
          {V2_ERRORS.map((e) => (
            <tr key={e.msg}>
              <td>
                <code>{e.msg}</code>
              </td>
              <td>{e.fix}</td>
            </tr>
          ))}
        </Table>
      </section>

      <section aria-labelledby="d-v1">
        <h2 id="d-v1">Version 1 files</h2>
        <p>
          A file with <code>version: 1</code> (or no version) works exactly as before, and its
          format is unchanged. It sits in the app's root directory, declares databases only, and is
          read during each build of that app. Everything below this heading is about version 1. If a
          member started the build, it waits for approval first, like any other build.
        </p>
      </section>

      <section aria-labelledby="d-what1">
        <h2 id="d-what1">What it does (version 1)</h2>
        <p>
          On every build, Modulo reads the file and makes sure each database it lists exists, is
          linked to the app, and shows up in the app as an environment variable holding the
          connection URL. Apps, domains and environment variables are managed in the panel.
        </p>
        <h3>Why use it</h3>
        <ul>
          <li>A new copy of the project gets its databases without clicking through the panel.</li>
          <li>The database setup is reviewed and versioned with the code that needs it.</li>
          <li>Nothing to remember: push, and the database is there before the app starts.</li>
        </ul>
      </section>

      <section aria-labelledby="d-min">
        <h2 id="d-min">The smallest file (version 1)</h2>
        <p>
          Put this at the app's root directory, named exactly <code>modulo.yml</code> (not{" "}
          <code>.yaml</code>). It creates a Postgres database called <code>postgres</code> and gives
          the app <code>DATABASE_URL</code>.
        </p>
        <CodeBlock code={MINIMAL} label="the smallest modulo.yml" />
        <p>
          An empty file, or one with only comments, is valid and does nothing. A repository without
          the file behaves as if the feature did not exist.
        </p>
      </section>

      <section aria-labelledby="d-full">
        <h2 id="d-full">A full example (version 1)</h2>
        <CodeBlock code={FULL} label="a full modulo.yml" />
        <p>
          Both forms mean the same thing; use the long form when you want a custom name, a second
          database of the same kind, or a different variable name.
        </p>
      </section>

      <section aria-labelledby="d-ref">
        <h2 id="d-ref">Field reference (version 1)</h2>
        <Table cols={["Field", "Type", "Default", "Notes"]} label="modulo.yml fields" stack>
          {FIELDS.map((f) => (
            <tr key={f.key}>
              <td>
                <code>{f.key}</code>
              </td>
              <td>{f.type}</td>
              <td>{f.def || "none"}</td>
              <td>{f.note}</td>
            </tr>
          ))}
        </Table>
        <h3>Limits</h3>
        <Table cols={["Limit", "Value"]} label="modulo.yml limits" stack>
          {LIMITS.map((l) => (
            <tr key={l.what}>
              <td>{l.what}</td>
              <td>{l.value}</td>
            </tr>
          ))}
        </Table>
        <p>
          The file must be plain YAML: one document, unique keys, no anchors, aliases, tags or merge
          keys, valid UTF-8, and a regular file (a symlink is refused). Unknown keys are an error,
          not ignored.
        </p>
      </section>

      <section aria-labelledby="d-life">
        <h2 id="d-life">When it is applied (version 1)</h2>
        <ul>
          <li>
            <b>On every build</b> of the app: a push to the production branch, or a manual build. It
            runs after the build mode is detected and before the image is built. There are no
            preview deploys, so only the production branch is ever read.
          </li>
          <li>
            <b>Where</b>: the file in the app's <b>root directory</b>. If the root directory is a
            subfolder, a <code>modulo.yml</code> at the repository root is ignored (the build log
            says so).
          </li>
          <li>
            <b>All or nothing.</b> Everything is planned first and written in one transaction. If
            anything is wrong, the build fails with the reasons in its log and nothing is created.
          </li>
          <li>
            <b>Missing database</b>: it is created with the default size limits and linked to the
            app. It shows a <b>created by modulo.yml</b> tag on the Databases page, with the app
            that asked for it. The deploy waits (up to two minutes) for it to be ready.
          </li>
          <li>
            <b>Existing database with that name</b>: it is reused and linked if it is not linked
            yet. Nothing is changed on it.
          </li>
          <li>
            <b>Already linked</b>: the log says so. Changing <code>env</code> or{" "}
            <code>version</code> later does not change an existing database or link; the log warns
            instead. Modulo does not upgrade databases yet.
          </li>
          <li>
            <b>Removing an entry never deletes anything.</b> The database and its link stay, and the
            build log notes that the entry is no longer in the file. Delete it on the Databases page
            if you want it gone.
          </li>
          <li>
            <b>Who is allowed</b>: a push is limited by the caps above. A manual build runs as the
            person who started it, who needs the developer role (or higher) in the project to create
            or link databases.
          </li>
        </ul>
      </section>

      <section aria-labelledby="d-never">
        <h2 id="d-never">What it can never do (version 1)</h2>
        <ul>
          <li>
            Set or read secrets. The connection URL is injected at deploy time and is never shown.
          </li>
          <li>Publish ports, mount volumes, add capabilities, or join other networks.</li>
          <li>Change a database's memory, CPU or disk limits.</li>
          <li>Delete or downgrade a database, or move it between projects.</li>
          <li>Create apps, domains or environment variables.</li>
        </ul>
        <Banner tone="info">
          Databases are only reachable from apps in the same project, on its private network. They
          have no public port.
        </Banner>
      </section>

      <section aria-labelledby="d-recipes">
        <h2 id="d-recipes">Recipes</h2>
        <h3>An app with Postgres</h3>
        <CodeBlock code={RECIPE_PG} label="app with Postgres" />
        <p>Read it in your app as the environment variable DATABASE_URL.</p>
        <h3>Postgres and Redis</h3>
        <CodeBlock code={RECIPE_TWO} label="Postgres and Redis" />
        <h3>Two Postgres databases with their own variables</h3>
        <CodeBlock code={RECIPE_NAMED} label="two Postgres databases" />
        <p>
          Both are Postgres, so the shorthand cannot be used. The first keeps the default variable
          name, the second needs its own.
        </p>
        <h3>Several apps in one repository</h3>
        <p>
          Each app has its own root directory and reads its own file. Two apps in one project can
          name the same database: the first build creates it, the second one links it.
        </p>
        <CodeBlock code={RECIPE_MONO} label="a file in a subfolder" />
        <h3>Custom domains</h3>
        <p>
          Not part of the file. Add domains on the app's <b>Domains</b> page.
        </p>
      </section>

      <section aria-labelledby="d-errors">
        <h2 id="d-errors">Errors and how to fix them (version 1)</h2>
        <p>
          A problem in the file fails the build, and the build log lists it with a line number (up
          to 10 at once). Fix the file and push again.
        </p>
        <Table cols={["Message", "What to do"]} label="modulo.yml errors" stack>
          {ERRORS.map((e) => (
            <tr key={e.msg}>
              <td>
                <code>{e.msg}</code>
              </td>
              <td>{e.fix}</td>
            </tr>
          ))}
        </Table>
        <p>
          Related:{" "}
          <Link to="/projects" className="link">
            your projects
          </Link>{" "}
          and each project's Databases page.
        </p>
      </section>
    </>
  );
}
