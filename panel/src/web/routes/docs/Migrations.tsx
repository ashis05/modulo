import { Link } from "@tanstack/react-router";
import { CodeBlock } from "../../components/CodeBlock";
import { Banner, Table } from "../../components/ui";

// Facts: the release step in the deploy, snapshots, the two rollback actions,
// AppSettings.tsx (the fields), agent/internal/moduloyml (the file keys). Keep them in step.

const PRISMA_DOCKERFILE = `FROM node:22-slim
WORKDIR /app
COPY package*.json ./
# prisma is a devDependency by default: keep the CLI in the final image.
RUN npm ci
COPY . .
RUN npx prisma generate && npm run build
ENV NODE_ENV=production
USER node
CMD ["npm", "start"]`;

const YML = `version: 2

apps:
  shop-api:
    release: npx prisma migrate deploy   # one line, up to 1024 characters
    release_timeout: 300                 # seconds, 30 to 1800 (default 600)
    rollback: npx knex migrate:down      # optional, for "Undo last migration"
    databases: [main]

databases:
  main: { type: postgres }
`;

const EXAMPLES: { tool: string; cmd: string; note: string }[] = [
  {
    tool: "Prisma",
    cmd: "npx prisma migrate deploy",
    note: "Prisma has no down command, so leave the rollback command empty and rely on Restore database.",
  },
  {
    tool: "Drizzle",
    cmd: "npx drizzle-kit migrate",
    note: "drizzle-kit is usually a devDependency. Keep it in the image.",
  },
  {
    tool: "Knex",
    cmd: "npx knex migrate:latest",
    note: "Rollback command: npx knex migrate:down (one step).",
  },
  {
    tool: "Django",
    cmd: "python manage.py migrate --noinput",
    note: "Rollback: python manage.py migrate <app> <previous migration>, if you want one.",
  },
  {
    tool: "Rails",
    cmd: "bin/rails db:migrate",
    note: "Rollback command: bin/rails db:rollback.",
  },
  {
    tool: "Alembic",
    cmd: "alembic upgrade head",
    note: "Rollback command: alembic downgrade -1.",
  },
  {
    tool: "goose",
    cmd: 'goose -dir migrations postgres "$DATABASE_URL" up',
    note: "Rollback command: the same with down. The goose binary must be in the image.",
  },
];

export function Migrations() {
  return (
    <>
      <section aria-labelledby="m-what">
        <h2 id="m-what">What a release command is</h2>
        <p>
          A release command is one line of shell that Modulo runs on every deploy, once, after the
          new image is pulled and before the new version starts. It is the place for database
          migrations. It runs in a container made from the new image, as the same user, with the
          same environment variables, limits and private network as the app, so{" "}
          <code>DATABASE_URL</code> and your other variables are there. It has no ports and no
          mounts.
        </p>
        <p>
          Set it in the app's <b>Settings</b> under Release (admin role), or with{" "}
          <code>release</code> in <code>modulo.yml</code>. Changing it does not deploy by itself; it
          applies from the next deploy.
        </p>
        <Banner tone="info">
          Don't put secrets in the command. It is shown back in the panel like any setting. Use
          environment variables.
        </Banner>
      </section>

      <section aria-labelledby="m-examples">
        <h2 id="m-examples">Examples</h2>
        <Table cols={["Tool", "Release command", "Notes"]} label="Release commands" stack>
          {EXAMPLES.map((e) => (
            <tr key={e.tool}>
              <td>{e.tool}</td>
              <td>
                <code>{e.cmd}</code>
              </td>
              <td>{e.note}</td>
            </tr>
          ))}
        </Table>
        <h3>The image needs a shell and the tool</h3>
        <p>
          The command runs as <code>/bin/sh -c "&lt;your command&gt;"</code>, so the image needs{" "}
          <code>/bin/sh</code>. A distroless image has none and the release fails with a clear
          message. The tool must be in the production image too. Many tools (the Prisma CLI,
          drizzle-kit) are devDependencies, and a production install leaves them out. Keep them:
          move them to <code>dependencies</code>, or install them in the final stage, as here:
        </p>
        <CodeBlock code={PRISMA_DOCKERFILE} label="A Dockerfile that keeps the Prisma CLI" />
      </section>

      <section aria-labelledby="m-run">
        <h2 id="m-run">What happens on a deploy</h2>
        <ul>
          <li>
            The release runs <b>once per deploy</b>, before the new version starts. The old version
            keeps serving the whole time.
          </li>
          <li>
            It has a <b>timeout</b>: 600 seconds by default, 30 to 1800. A release that runs past it
            is stopped and counts as failed.
          </li>
          <li>
            If it fails, times out or can't start,{" "}
            <b>the deploy fails and the old version keeps serving</b>. The log shows the tool's own
            output and the exit code.
          </li>
          <li>
            Its output is in the deployment's log, under the same visibility as the rest of the
            deploy log (project viewers and up), with secrets removed the same way.
          </li>
          <li>
            It must be <b>safe to run twice</b>. A deploy that is retried, for example after the
            server restarts mid-release, runs it again. Tools that record applied migrations (all of
            the above) are.
          </li>
        </ul>
        <h3>A rollback deploy skips it</h3>
        <p>
          Promoting an older deployment (the one-click rollback) does not run the release command.
          That deploy goes back to old code and never runs migrations again, because running the old
          version's migrate command against a newer schema could do harm. To change the database,
          use the two actions below.
        </p>
      </section>

      <section aria-labelledby="m-snapshots">
        <h2 id="m-snapshots">Snapshots</h2>
        <p>
          Before the release command runs, Modulo takes a snapshot of each Postgres database linked
          to the app. It is what makes "Restore database" possible.
        </p>
        <ul>
          <li>
            <b>What:</b> a dump of the database, <b>encrypted</b>, kept on the Modulo server in its
            own storage, never in the app's containers. Redis is not snapshotted.
          </li>
          <li>
            <b>How many:</b> the last 3 per database. Older ones are removed.
          </li>
          <li>
            <b>Size:</b> a database over 2 GB is skipped, with a warning in the deploy log, and the
            release carries on without it. There is also a limit on the total space snapshots use.
          </li>
          <li>
            <b>A failed snapshot blocks the release.</b> The deploy fails and the old version keeps
            serving, because the snapshot is what makes undoing safe.
          </li>
        </ul>
        <Banner tone="run">
          Snapshots are <b>not a backup</b>. They live on the same server as the database and only
          the last few are kept. For real backups connect a backup bucket (see{" "}
          <Link to="/docs/$doc" params={{ doc: "databases" }} className="link">
            Databases
          </Link>
          ).
        </Banner>
      </section>

      <section aria-labelledby="m-undo">
        <h2 id="m-undo">Undoing a migration</h2>
        <p>
          The app's <b>Migrations</b> tab has two actions. Neither deploys code or builds anything.
        </p>
        <h3>Undo last migration</h3>
        <p>
          Runs the app's <b>rollback command</b>, in the image of the version that is live now (it
          contains the migration files that were applied). Only offered when a rollback command is
          set. The app is <b>not stopped</b>, so for a moment the running code may use a column the
          command has just removed. Tools without a down command, such as Prisma, have no rollback
          command; use the restore.
        </p>
        <h3>Restore database</h3>
        <p>
          Replaces the database's content with a snapshot taken before a release. Before it starts:
        </p>
        <ul>
          <li>
            <b>It loses newer data.</b> Everything written since the snapshot is gone.
          </li>
          <li>
            The order is:{" "}
            <b>
              stop the apps, wait for their connections to close, take a safety copy, restore, start
              the apps again
            </b>
            .
          </li>
          <li>
            It <b>stops every app linked to that database</b> first and names them in the dialog.
            They are started again at the end, even if the restore fails.
          </li>
          <li>
            The <b>safety snapshot</b> of the current state is taken after the apps are stopped, so
            it holds everything. If it fails, the restore is refused.
          </li>
          <li>
            The restore runs as <b>the app's own database role</b>. If the database holds objects
            that role doesn't own (<code>foreign_objects</code>), the restore is refused with
            nothing changed.
          </li>
        </ul>
        <p>
          A restore only changes data. Code is not rolled back: promote an older deployment for
          that.
        </p>
        <h3>Who can do it</h3>
        <p>
          An admin's action runs directly. A member's "Undo last migration" or "Restore database"
          files an <b>approval request</b>, as builds and deploys do, and runs when an admin
          approves it. A waiting request <b>expires after 24 hours</b>. When an admin approves,
          Modulo checks again that the action is still possible, and asks them to type the app's
          name.
        </p>
      </section>

      <section aria-labelledby="m-yml">
        <h2 id="m-yml">In modulo.yml</h2>
        <p>
          Version 2 files take three keys per app: <code>release</code>,{" "}
          <code>release_timeout</code> and <code>rollback</code>. They are not allowed in version 1.
        </p>
        <CodeBlock code={YML} label="modulo.yml with a release command" />
        <p>
          Like every key, one you write belongs to the file: the field is read-only in Settings
          ("Managed by modulo.yml"). An admin's push applies it; a member's push waits for an admin
          to approve. See{" "}
          <Link to="/docs/$doc" params={{ doc: "modulo-yml" }} className="link">
            modulo.yml
          </Link>
          .
        </p>
      </section>
    </>
  );
}
