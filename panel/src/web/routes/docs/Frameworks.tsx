import { CodeBlock } from "../../components/CodeBlock";
import { Banner, Table } from "../../components/ui";

// Facts: agent/internal/build/mode.go (Dockerfile wins, else Railpack), agent/Dockerfile (Railpack
// pinned at v0.45.0), buildkitd.toml (what a RUN step can reach), agent/internal/deploy/spec.go
// (non-root rule, PORT and HOSTNAME), AppSettings.tsx (limits). The provider list is the directory
// core/providers of Railpack v0.45.0; update it when the pin moves.

const NEXT = `{
  "scripts": {
    "build": "next build",
    "start": "next start"
  }
}`;

const EXPRESS = `import express from "express";

const app = express();
app.get("/", (_req, res) => res.send("hello"));

// Modulo sets PORT and wants every interface, not just localhost.
const port = Number(process.env.PORT ?? 8080);
app.listen(port, "0.0.0.0");`;

const PYTHON = `# requirements.txt
flask
gunicorn

# Procfile (at the app's root directory)
web: gunicorn app:app --bind 0.0.0.0:$PORT`;

const PYAPP = `# app.py
from flask import Flask

app = Flask(__name__)

@app.get("/")
def index():
    return "hello"`;

const GO = `package main

import (
	"fmt"
	"net/http"
	"os"
)

func main() {
	http.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprintln(w, "hello")
	})
	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}
	http.ListenAndServe("0.0.0.0:"+port, nil)
}`;

const DOCKERFILE = `FROM node:22-alpine
WORKDIR /app
COPY package*.json ./
RUN npm ci --omit=dev
COPY . .

# Run as a non-root user. A number is the safest form.
USER 1000:1000

# Modulo sets PORT; listen on it, on 0.0.0.0.
CMD ["node", "server.js"]`;

const LANGS: { lang: string; note: string }[] = [
  {
    lang: "Node.js",
    note: "npm, pnpm, Yarn and Bun projects. Common frameworks such as Next.js or Vite are generally supported, but check the Railpack docs for yours.",
  },
  {
    lang: "Python",
    note: "pip, Poetry, uv and similar. Django, Flask and FastAPI are, for example, handled by Railpack.",
  },
  { lang: "Go", note: "A go.mod project with a main package." },
  { lang: "Java", note: "Maven and Gradle projects." },
  { lang: "PHP", note: "For example Laravel; see the Railpack docs." },
  { lang: "Ruby", note: "For example Rails; see the Railpack docs." },
  { lang: "Rust", note: "Cargo projects." },
  { lang: "Deno", note: "" },
  { lang: ".NET", note: "" },
  { lang: "Elixir and Gleam", note: "" },
  { lang: "C++ and Zig", note: "" },
  { lang: "Static sites", note: "A folder of HTML served as is." },
  {
    lang: "Shell scripts and Procfile",
    note: "A start script, or a Procfile: Railpack uses its web: line as the start command.",
  },
];

export function Frameworks() {
  return (
    <>
      <section aria-labelledby="f-how">
        <h2 id="f-how">How Modulo builds your code</h2>
        <p>
          For each build Modulo looks at the app's <b>root directory</b>:
        </p>
        <ul>
          <li>
            If it contains a regular file named <code>Dockerfile</code>, that Dockerfile is built.
            (A Dockerfile that is a symlink pointing outside the repository is ignored.)
          </li>
          <li>
            Otherwise <b>Railpack</b> inspects the code, picks a language and writes a build plan
            with no configuration from you.
          </li>
        </ul>
        <p>
          The result is an image pushed to Modulo's private registry and started as a container. The
          build log shows which of the two ran.
        </p>
      </section>

      <section aria-labelledby="f-railpack">
        <h2 id="f-railpack">What Railpack detects</h2>
        <p>
          This instance runs Railpack <code>v0.45.0</code>. Its providers cover the languages below;
          framework support inside each is Railpack's, so check the{" "}
          <a
            className="link"
            href="https://railpack.com/languages/node"
            target="_blank"
            rel="noreferrer"
          >
            Railpack documentation
          </a>{" "}
          for the exact list when you doubt one.
        </p>
        <Table cols={["Language", "Notes"]} label="Languages Railpack builds" stack>
          {LANGS.map((l) => (
            <tr key={l.lang}>
              <td>{l.lang}</td>
              <td>{l.note || "Detected by its usual project files."}</td>
            </tr>
          ))}
        </Table>
        <p>Anything else works if you write a Dockerfile.</p>
      </section>

      <section aria-labelledby="f-run">
        <h2 id="f-run">What your app must do</h2>
        <ul>
          <li>
            <b>
              Listen on <code>$PORT</code>, on all interfaces.
            </b>{" "}
            Modulo sets <code>PORT</code> to the port in the app's Settings (8080 unless you changed
            it) and <code>HOSTNAME</code> to <code>0.0.0.0</code>. Both are reserved: a variable
            with either name is ignored in favour of Modulo's. If your app ignores them, set the
            Port setting to the one it uses.
          </li>
          <li>
            <b>Run as a non-root user.</b> Apps never run as uid 0. If the image sets no{" "}
            <code>USER</code> (or <code>root</code>), Modulo runs it as <code>1000:1000</code>. If
            the image's <code>USER</code> maps to uid 0 or names a user the image does not define,
            the deploy fails with a message telling you to end the Dockerfile with something like{" "}
            <code>USER 1000:1000</code>.
          </li>
          <li>
            <b>Expect a hardened container.</b> All capabilities dropped, no privilege escalation,
            its own project network only, no published ports, and a read-only filesystem by default.
            Write to <code>/tmp</code> or turn the read-only switch off in Settings if the app fails
            with "read-only file system".
          </li>
          <li>
            <b>Fit the limits.</b> CPU 100 to 4000 millicores (500 by default), memory 64 to 4096 MB
            (256 by default). An app over its memory limit is killed and shows up as a crash in
            Metrics.
          </li>
          <li>
            <b>Keep the image config small.</b> An image whose configuration is over 256 KiB
            (usually huge <code>ENV</code> or <code>LABEL</code> values) is refused.
          </li>
        </ul>
      </section>

      <section aria-labelledby="f-root">
        <h2 id="f-root">Monorepos and the root directory</h2>
        <p>
          Set the app's <b>Root directory</b> to the subfolder (for example <code>apps/web</code>).
          The Dockerfile check, Railpack, and <code>modulo.yml</code> all use that folder, and it is
          also the Docker build context, so a Dockerfile there cannot copy files from outside it.
          The path must be relative and stay inside the repository. Two apps in one repository can
          share a project with different root directories.
        </p>
      </section>

      <section aria-labelledby="f-net">
        <h2 id="f-net">What a build can reach</h2>
        <p>
          Build steps run in an isolated BuildKit container. A <code>RUN</code> step can reach the
          internet, so installing packages works. It cannot reach Modulo's panel, its databases,
          your project databases or other apps, and <code>RUN --network=host</code> is refused.
          Build secrets are not available: do not expect your environment variables during the
          build. They reach the app only when it runs.
        </p>
        <Banner tone="info">
          Environment variables are set for the running container, not the build. If a framework
          needs a value at build time (for example a public URL baked into a front end), commit it
          or read it at runtime instead.
        </Banner>
      </section>

      <section aria-labelledby="f-ex">
        <h2 id="f-ex">Examples</h2>
        <h3>Next.js (Railpack)</h3>
        <p>
          No Dockerfile. Railpack detects Next.js from <code>package.json</code>; it needs a{" "}
          <code>build</code> and a <code>start</code> script, and <code>next start</code> already
          reads <code>PORT</code> and <code>HOSTNAME</code>.
        </p>
        <CodeBlock code={NEXT} label="Next.js scripts" />
        <h3>Node and Express (Railpack)</h3>
        <p>
          A <code>package.json</code> with a <code>start</code> script (or a <code>main</code> file)
          is enough. Listen on <code>PORT</code>:
        </p>
        <CodeBlock code={EXPRESS} label="Express server" />
        <h3>Python (Railpack)</h3>
        <p>
          List your dependencies in <code>requirements.txt</code> (or <code>pyproject.toml</code>)
          and say how to start the server with a <code>Procfile</code>:
        </p>
        <CodeBlock code={PYTHON} label="Python files" />
        <CodeBlock code={PYAPP} label="Flask app" />
        <h3>Go (Railpack)</h3>
        <p>
          A <code>go.mod</code> and a <code>main</code> package. Railpack builds the binary and runs
          it.
        </p>
        <CodeBlock code={GO} label="Go server" />
        <h3>Your own Dockerfile</h3>
        <p>
          Put a <code>Dockerfile</code> in the root directory and Modulo uses it instead of
          Railpack. The one thing it checks is the <code>USER</code>:
        </p>
        <CodeBlock code={DOCKERFILE} label="Dockerfile" />
      </section>
    </>
  );
}
