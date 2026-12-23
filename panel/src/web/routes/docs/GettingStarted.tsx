import { Link } from "@tanstack/react-router";
import { Banner, Table } from "../../components/ui";

// Written from the panel's own pages (NewProject, NewApp, AppSettings, Domains, Members) and from
// panel/src/server/permissions.ts. The example host is a placeholder: never put a real domain here.

const ROLES: { role: string; can: string }[] = [
  {
    role: "viewer",
    can: "See apps and deployments, build logs, runtime logs and metrics.",
  },
  {
    role: "developer",
    can: "Everything a viewer can, plus request a build, redeploy or rollback (a project admin approves it), edit environment variables, add, link and restart databases, read database contents, see backups.",
  },
  {
    role: "admin",
    can: "Everything a developer can, plus approve requests and deploy directly, create and delete apps, change limits, manage domains, members and Cloudflare accounts, write to databases, manage and restore backups.",
  },
  {
    role: "owner",
    can: "Everything an admin can, plus delete databases, manage database logins, transfer or delete the project.",
  },
];

export function GettingStarted() {
  return (
    <>
      <section aria-labelledby="g-flow">
        <h2 id="g-flow">The short version</h2>
        <p>
          You create a <b>project</b>, add an <b>app</b> from a GitHub repository, and push to its
          production branch. Modulo builds the code into a container, starts it, and serves it at{" "}
          <code>&lt;app&gt;.example.com</code> (your instance's base domain replaces{" "}
          <code>example.com</code>). Only the production branch deploys: there are no preview
          deploys for pull requests.
        </p>
      </section>

      <section aria-labelledby="g-project">
        <h2 id="g-project">1. Create a project</h2>
        <p>
          A project groups apps, databases and members, and gets a private network of its own. Open{" "}
          <Link to="/projects/new" className="link">
            New project
          </Link>
          , give it a name and a slug. You become its owner and can invite people afterwards.
        </p>
      </section>

      <section aria-labelledby="g-app">
        <h2 id="g-app">2. Add an app from a GitHub repository</h2>
        <p>
          On the project's Overview, choose <b>New app</b>. The first time, you install the Modulo
          GitHub App on your account or organization and pick the repositories it may use. That
          install is what lets Modulo read your code (read-only) and learn about pushes, and GitHub
          only grants access to the repositories you select. If a repository is missing from the
          list, use <b>Install or configure the GitHub App</b> on that page.
        </p>
        <p>Then fill in the app:</p>
        <ul>
          <li>
            <b>Name and slug.</b> The slug is the host name (<code>&lt;slug&gt;.example.com</code>),
            is unique across the whole instance, and cannot be changed later.
          </li>
          <li>
            <b>Production branch.</b> A push to this branch starts a build. It defaults to the
            repository's default branch.
          </li>
          <li>
            <b>Root directory.</b> Where the app lives in the repository; <code>.</code> for the
            root, or a subfolder for a monorepo.
          </li>
          <li>
            <b>Port, CPU and memory.</b> Defaults are 8080, 500 millicores and 256 MB. The limits
            can be raised later in the app's Settings and apply from the next deploy.
          </li>
          <li>
            <b>Build mode</b> is automatic: a Dockerfile if there is one, otherwise Railpack. See{" "}
            <Link to="/docs/$doc" params={{ doc: "frameworks" }} className="link">
              Frameworks and build
            </Link>
            .
          </li>
        </ul>
      </section>

      <section aria-labelledby="g-push">
        <h2 id="g-push">3. Push, build, deploy</h2>
        <p>On every push to the production branch Modulo:</p>
        <ol>
          <li>Receives GitHub's push event and queues a build.</li>
          <li>
            Clones the commit, reads <code>modulo.yml</code> if the app has one, and builds the
            image. A build that runs longer than 15 minutes (the default) is stopped.
          </li>
          <li>
            Starts the new container with your environment variables, waits until it is healthy (the
            port accepts connections, or the health check path answers 2xx or 3xx), and routes the
            app's host name to it.
          </li>
        </ol>
        <p>
          The app is then at <code>https://&lt;slug&gt;.example.com</code>. You can also start a
          build by hand from the app's Builds page, and redeploy or roll back from Deployments. A
          build you start by hand deploys when it succeeds, like a push.
        </p>
        <p>
          A project admin or owner can <b>stop</b> a build that is queued or running, from the
          Builds page or the build's own page. The build ends as cancelled, and the version that is
          live keeps serving.
        </p>
      </section>

      <section aria-labelledby="g-where">
        <h2 id="g-where">4. Where to look when something happens</h2>
        <Table cols={["Page (inside an app)", "What it shows"]} label="App pages" stack>
          <tr>
            <td>Builds</td>
            <td>
              Every build with its status and duration. Start a build, stop one that is running, or
              open one for the full build log.
            </td>
          </tr>
          <tr>
            <td>Deployments</td>
            <td>Every deploy with its status. Promote an older one, or redeploy.</td>
          </tr>
          <tr>
            <td>Runtime logs</td>
            <td>What the running container prints, live and history.</td>
          </tr>
          <tr>
            <td>Metrics</td>
            <td>CPU, memory and network graphs, and crash details.</td>
          </tr>
          <tr>
            <td>Environment</td>
            <td>
              Variables for the app. They are <b>write-only</b>: values are sealed when you save and
              never shown again, so to change one you set it again. They reach the container at the
              next deploy.
            </td>
          </tr>
          <tr>
            <td>Domains</td>
            <td>
              Custom domains. Either add one CNAME record at any DNS provider, or connect a
              Cloudflare account and let Modulo manage the record. A host name belongs to exactly
              one app.
            </td>
          </tr>
          <tr>
            <td>Settings</td>
            <td>
              Root directory, port, health check, start timeout, CPU and memory, and the read-only
              filesystem switch.
            </td>
          </tr>
        </Table>
        <Banner tone="info">
          <code>PORT</code> and <code>HOSTNAME</code> are set by Modulo and cannot be overridden.
          Your app should listen on <code>$PORT</code> on all interfaces.
        </Banner>
      </section>

      <section aria-labelledby="g-approvals">
        <h2 id="g-approvals">Approvals</h2>
        <p>
          Approval is for members only. A <b>project admin or owner</b> pushes, builds, redeploys
          and rolls back directly, and their changes to <code>modulo.yml</code> apply at once.
        </p>
        <p>
          A developer who starts a build, redeploys or rolls back makes a request instead. It waits
          on the project's <b>Approvals</b> page until a project admin approves or rejects it.
          Viewers cannot request any of these. A git push is different: anyone who pushes and is not
          a project admin or owner (a viewer or someone Modulo cannot identify too) makes a waiting
          request. Nothing is built or changed before approval. A push made with a write deploy key
          can count as a push by a project admin and apply with no approval, so use read-only deploy
          keys where possible.
        </p>
        <ul>
          <li>
            If an admin pushes or merges on top of a member's commits, those commits apply too.
          </li>
          <li>
            A <code>modulo.yml</code> request lists what will change. Removing an app from the file
            deletes it on an admin's push. In a member's request, the approving admin types the
            app's name to delete it, or keeps the app and manages it in the panel.
          </li>
          <li>A newer push replaces a request that is still waiting.</li>
        </ul>
        <p>
          See{" "}
          <Link to="/docs/$doc" params={{ doc: "modulo-yml" }} className="link">
            modulo.yml
          </Link>{" "}
          for the file.
        </p>
      </section>

      <section aria-labelledby="g-members">
        <h2 id="g-members">Members and roles</h2>
        <p>
          Invite people from the project's <b>Members</b> page (admins and owners). Every member has
          one role in the project:
        </p>
        <Table cols={["Project role", "Can"]} label="Project roles" stack>
          {ROLES.map((r) => (
            <tr key={r.role}>
              <td>
                <code>{r.role}</code>
              </td>
              <td>{r.can}</td>
            </tr>
          ))}
        </Table>
        <p>
          Separately, everyone has a <b>platform role</b>: <code>member</code> or <code>admin</code>
          . A platform admin passes every project check and manages the instance itself (the
          Platform and Access rules pages in the account menu). A member only has what their project
          roles give them. Parts of the panel you may not use stay visible with a lock and the
          reason, and the server refuses the action either way.
        </p>
      </section>

      <section aria-labelledby="g-next">
        <h2 id="g-next">Next</h2>
        <ul>
          <li>
            <Link to="/docs/$doc" params={{ doc: "frameworks" }} className="link">
              Frameworks and build
            </Link>{" "}
            for what your repository needs.
          </li>
          <li>
            <Link to="/docs/$doc" params={{ doc: "databases" }} className="link">
              Databases
            </Link>{" "}
            to add Postgres or Redis.
          </li>
          <li>
            <Link to="/docs/$doc" params={{ doc: "migrations" }} className="link">
              Migrations
            </Link>{" "}
            to run a release command, such as database migrations, on every deploy.
          </li>
          <li>
            <Link to="/docs/$doc" params={{ doc: "modulo-yml" }} className="link">
              modulo.yml
            </Link>{" "}
            to declare apps and databases in your repository.
          </li>
        </ul>
      </section>
    </>
  );
}
