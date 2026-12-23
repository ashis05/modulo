import { Link } from "@tanstack/react-router";
import { CodeBlock } from "../../components/CodeBlock";
import { Banner, Table } from "../../components/ui";

// Facts: contracts/databases.go (versions, defaults, caps), DatabaseDialogs.tsx (create and link),
// nav.ts (database pages), permissions.ts (who may do what). Keep them in step.

const NODE = `import pg from "pg";

// DATABASE_URL is injected by Modulo; never put the URL in your repository.
const pool = new pg.Pool({ connectionString: process.env.DATABASE_URL });

const { rows } = await pool.query("select now()");
console.log(rows[0]);`;

const NODE_REDIS = `import { createClient } from "redis";

const redis = createClient({ url: process.env.REDIS_URL });
await redis.connect();
await redis.set("hello", "world");`;

const PYTHON = `import os
import psycopg

with psycopg.connect(os.environ["DATABASE_URL"]) as conn:
    print(conn.execute("select now()").fetchone())`;

const YML = `version: 1
databases:
  postgres:
  redis:`;

export function Databases() {
  return (
    <>
      <section aria-labelledby="d-what">
        <h2 id="d-what">What you get</h2>
        <p>
          Modulo runs databases as containers on the same server as your apps, one per database,
          each on the private network of its project. There is no public port: only apps in the same
          project can reach a database, by its connection URL.
        </p>
        <Table cols={["Engine", "Versions", "Default limits"]} label="Supported databases" stack>
          <tr>
            <td>Postgres</td>
            <td>18 (default), 17</td>
            <td>512 MB memory, 1 CPU, 2 GB disk</td>
          </tr>
          <tr>
            <td>Redis</td>
            <td>7 (default), 8</td>
            <td>128 MB memory, 0.5 CPU, 512 MB disk</td>
          </tr>
        </Table>
        <p>
          A project can have up to 4 databases, and the whole instance up to 12. Limits per database
          are fixed by Modulo for now.
        </p>
      </section>

      <section aria-labelledby="d-add">
        <h2 id="d-add">Add one</h2>
        <h3>From the panel</h3>
        <p>
          Open the project's <b>Databases</b> page and choose add. Pick the type and a name, and
          optionally tick the apps to link. It needs the developer role. The database starts in{" "}
          <i>creating</i> and becomes <i>ready</i> in a few seconds.
        </p>
        <h3>From your repository</h3>
        <p>
          Commit a <code>modulo.yml</code>; the next build creates what is missing and links it:
        </p>
        <CodeBlock code={YML} label="modulo.yml with Postgres and Redis" />
        <p>
          See{" "}
          <Link to="/docs/$doc" params={{ doc: "modulo-yml" }} className="link">
            modulo.yml
          </Link>{" "}
          for every field.
        </p>
      </section>

      <section aria-labelledby="d-link">
        <h2 id="d-link">Link it to an app</h2>
        <p>
          A database does nothing for an app until it is linked. Linking puts the connection URL in
          the app's environment: <code>DATABASE_URL</code> for Postgres and <code>REDIS_URL</code>{" "}
          for Redis. If the app already has a variable with that name, or you link two databases of
          one kind, you choose another name in the link dialog (or with <code>env</code> in{" "}
          <code>modulo.yml</code>). Linked apps pick the URL up at their next deploy; the database's
          page can also redeploy the linked apps for you (developer role). The URL is never shown
          anywhere.
        </p>
        <Banner tone="info">
          Rotating the password redeploys the linked apps so they get the new one. Restarting a
          database drops connections for a few seconds; the data is kept.
        </Banner>
      </section>

      <section aria-labelledby="d-use">
        <h2 id="d-use">Connect from your code</h2>
        <h3>Node and Postgres</h3>
        <CodeBlock code={NODE} label="Node and Postgres" />
        <h3>Node and Redis</h3>
        <CodeBlock code={NODE_REDIS} label="Node and Redis" />
        <h3>Python and Postgres</h3>
        <CodeBlock code={PYTHON} label="Python and Postgres" />
      </section>

      <section aria-labelledby="d-panel">
        <h2 id="d-panel">Working with the data</h2>
        <ul>
          <li>
            <b>Postgres:</b> <b>Tables</b> browses rows and <b>Console</b> runs SQL. Both start in a
            read mode (developer role); changes need the admin role.
          </li>
          <li>
            <b>Redis:</b> <b>Keys</b> scans and reads keys.
          </li>
          <li>
            <b>Connect</b> and <b>Access</b> explain how to reach the database from your own
            computer with a personal login for a limited time, since nothing is public.
          </li>
          <li>
            <b>Logs</b> and <b>Metrics</b> show what the database prints and how it behaves. Logs
            need the developer role because Postgres logs can contain data.
          </li>
          <li>
            <b>Backups:</b> when an admin has connected a backup bucket for the project, databases
            are backed up there and an admin can restore one. Without a bucket there are no backups.
            Deleting a database asks for a final backup by default.
          </li>
        </ul>
      </section>

      <section aria-labelledby="d-who">
        <h2 id="d-who">Who can do what</h2>
        <Table cols={["Role", "Databases"]} label="Database permissions" stack>
          <tr>
            <td>viewer</td>
            <td>Database metrics only.</td>
          </tr>
          <tr>
            <td>developer</td>
            <td>Add, link, restart, read data, logs.</td>
          </tr>
          <tr>
            <td>admin</td>
            <td>Rotate the password, write data, download a dump, manage backups.</td>
          </tr>
          <tr>
            <td>owner</td>
            <td>Delete a database, manage everyone's personal logins.</td>
          </tr>
        </Table>
      </section>
    </>
  );
}
