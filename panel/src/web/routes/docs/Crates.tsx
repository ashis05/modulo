import { Link } from "@tanstack/react-router";
import { CodeBlock } from "../../components/CodeBlock";
import { Banner, Table } from "../../components/ui";

// Facts: contracts/crates.go (caps, names, part size), crates.ts and crate-browser.ts
// (permissions and refusals), lib/crates.ts (previews, uploads). Keep them in step.

const YML = `version: 2
apps:
  shop-web:
    port: 3000
    crates: [uploads, exports]

crates:
  uploads: {}
  exports:
    quota_mb: 2048
    env_prefix: EXPORTS_S3_`;

const NODE = `import { S3Client, PutObjectCommand, GetObjectCommand } from "@aws-sdk/client-s3";

// Modulo sets these at deploy time. Never put a key in your repository.
const s3 = new S3Client({
  endpoint: process.env.S3_ENDPOINT,
  region: process.env.S3_REGION,
  forcePathStyle: process.env.S3_FORCE_PATH_STYLE === "true",
  credentials: {
    accessKeyId: process.env.S3_ACCESS_KEY_ID,
    secretAccessKey: process.env.S3_SECRET_ACCESS_KEY,
  },
});

await s3.send(
  new PutObjectCommand({ Bucket: process.env.S3_BUCKET, Key: "hello.txt", Body: "hi" }),
);
const got = await s3.send(
  new GetObjectCommand({ Bucket: process.env.S3_BUCKET, Key: "hello.txt" }),
);
console.log(await got.Body.transformToString());`;

const PYTHON = `import os
import boto3
from botocore.config import Config

s3 = boto3.client(
    "s3",
    endpoint_url=os.environ["S3_ENDPOINT"],
    region_name=os.environ["S3_REGION"],
    aws_access_key_id=os.environ["S3_ACCESS_KEY_ID"],
    aws_secret_access_key=os.environ["S3_SECRET_ACCESS_KEY"],
    config=Config(s3={"addressing_style": "path"}),
)
s3.put_object(Bucket=os.environ["S3_BUCKET"], Key="hello.txt", Body=b"hi")`;

export function Crates() {
  return (
    <>
      <section aria-labelledby="c-what">
        <h2 id="c-what">What you get</h2>
        <p>
          A <b>crate</b> is a private storage bucket for one project, reached over the S3 protocol.
          Modulo runs it on the same server as your apps, so it works with the AWS SDK, boto3 or any
          other S3 client. Files live on the server's disk. A project can have up to 5 crates and
          the server up to 12; each crate has a quota (5 GB by default, 100 MB to 10 GB).
        </p>
        <Banner tone="run">
          <b>There is no backup and no copy.</b> A crate is one disk, so a disk failure loses its
          files. Keep anything you can't recreate somewhere else too.
        </Banner>
        <p>
          The quota is <b>approximate</b>: the storage service checks it when a write starts, so a
          burst of writes can run a little over, and the size shown is refreshed every few minutes.
          A crate over its quota refuses writes and still allows reads and deletes. Uploads that
          were started and never finished are cleaned up after 2 hours, or straight away when the
          crate is at its quota or the server is low on disk, so they don't use up space.
        </p>
      </section>

      <section aria-labelledby="c-add">
        <h2 id="c-add">Add one and link it</h2>
        <h3>From the panel</h3>
        <p>
          Open the project's <b>Crates</b> page and add one (developer role). Open the crate, go to{" "}
          <b>Links</b> and link an app. Linking gives the app its own access key, made for that link
          and for that crate only; it can't reach any other crate. The app gets six variables at its
          next deploy, and the crate page can redeploy the linked apps for you.
        </p>
        <Table cols={["Variable", "Value"]} label="Variables an app gets" stack>
          <tr>
            <td className="mono">S3_ENDPOINT</td>
            <td>
              <code>https://s3.&lt;your domain&gt;</code>
            </td>
          </tr>
          <tr>
            <td className="mono">S3_REGION</td>
            <td>
              <code>garage</code>
            </td>
          </tr>
          <tr>
            <td className="mono">S3_BUCKET</td>
            <td>The bucket name, shown on the crate's Links tab once it is ready.</td>
          </tr>
          <tr>
            <td className="mono">S3_ACCESS_KEY_ID</td>
            <td>Set at deploy, never shown.</td>
          </tr>
          <tr>
            <td className="mono">S3_SECRET_ACCESS_KEY</td>
            <td>Set at deploy, write-only, never shown.</td>
          </tr>
          <tr>
            <td className="mono">S3_FORCE_PATH_STYLE</td>
            <td>
              <code>true</code> (the bucket is in the path, not the host name)
            </td>
          </tr>
        </Table>
        <p>
          A second crate on the same app needs its own prefix, for example <code>UPLOADS_S3_</code>,
          so its six names don't clash. Pick it in the link dialog.
        </p>
        <h3>From your repository</h3>
        <p>
          Declare crates in <code>modulo.yml</code>; the next push creates what is missing and links
          it. A crate removed from the file stays, and the file never changes the quota or prefix of
          a crate that already exists. While the file lists crates for an app, only an admin can
          unlink one in the panel, and the next push may link it again unless the file drops it.
        </p>
        <CodeBlock code={YML} label="modulo.yml with two crates" />
        <p>
          See{" "}
          <Link to="/docs/$doc" params={{ doc: "modulo-yml" }} className="link">
            modulo.yml
          </Link>{" "}
          for every field. The name <code>s3</code> is reserved and can't be an app name, because
          the storage host is <code>s3.&lt;your domain&gt;</code>.
        </p>
      </section>

      <section aria-labelledby="c-use">
        <h2 id="c-use">Use it from your code</h2>
        <h3>Node</h3>
        <CodeBlock code={NODE} label="Node with the AWS SDK" />
        <h3>Python</h3>
        <CodeBlock code={PYTHON} label="Python with boto3" />
      </section>

      <section aria-labelledby="c-keys">
        <h2 id="c-keys">Keys</h2>
        <ul>
          <li>
            <b>Unlink</b> an app and its key stops working at once. A running container keeps the
            old variables until it is redeployed, and its requests fail meanwhile.
          </li>
          <li>
            <b>Rotate</b> (admin role) makes a new key for one link. The old one keeps working until
            the app is redeployed, and for one hour at most.
          </li>
          <li>
            Keys are never shown in the panel, in logs or in the build output. Only the app that is
            linked gets them.
          </li>
        </ul>
      </section>

      <section aria-labelledby="c-browse">
        <h2 id="c-browse">The file browser</h2>
        <p>
          The crate page lists folders and files, and lets a developer upload, download, make a
          folder and delete. Files travel straight between your browser and the storage host over a
          link that works for five minutes, for one file and one action; they don't pass through the
          panel.
        </p>
        <ul>
          <li>
            <b>Upload:</b> drag files in or choose them. Files over 16 MB go in 16 MB parts, three
            at a time, each part retried if it fails, and you can cancel. Parts stay far under
            Cloudflare's 100 MB request limit, which a single large upload would hit. A file that is
            clearly bigger than the space left is refused before it starts.
          </li>
          <li>
            <b>Preview:</b> images (PNG, JPEG, GIF, WebP, AVIF), plain text and JSON only. HTML, SVG
            and XML are never rendered: they can only be downloaded, so an uploaded page can't run
            in your session. PDFs are download-only. Text shows the first 256 KB.
          </li>
          <li>
            <b>Download</b> always saves the file; it never opens it in the browser.
          </li>
          <li>
            <b>Delete</b> a folder and you are told how many files it holds, and asked to type that
            number.
          </li>
          <li>
            <b>Search</b> matches names that start with what you type, in the folder you are in.
          </li>
        </ul>
      </section>

      <section aria-labelledby="c-who">
        <h2 id="c-who">Who can do what</h2>
        <Table cols={["Role", "Crates"]} label="Crate permissions" stack>
          <tr>
            <td>viewer</td>
            <td>See the list, sizes and linked apps. No file browser, no download.</td>
          </tr>
          <tr>
            <td>developer</td>
            <td>Add, link and unlink, browse, preview, download, upload and delete files.</td>
          </tr>
          <tr>
            <td>admin</td>
            <td>Rotate a key, change a quota.</td>
          </tr>
          <tr>
            <td>owner</td>
            <td>Delete a crate (type its name to confirm).</td>
          </tr>
        </Table>
      </section>
    </>
  );
}
