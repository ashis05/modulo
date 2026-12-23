# Releasing

Release images are built from `main` and pushed to `ghcr.io/<owner>/<image>:<full commit sha>`. Images: `modulo-panel`, `modulo-migrate`, `modulo-agent`, `modulo-dbq`, `modulo-dbgate`. Deploys pin a sha.

## Normal path: GitHub Actions

- **CI** (`.github/workflows/ci.yml`) runs on pushes to `main` and on pull requests. Branches are tested through their pull request, so a commit is not tested twice. Changes that touch only `**/*.md`, `docs/**`, `design/**` or `LICENSE` do not run CI. A commit message containing `[skip ci]` skips it too.
- **Release** (`.github/workflows/release.yml`) runs only after CI succeeded on a push to `main`, and builds that exact commit. So a doc-only push to `main` releases nothing. Release checks whether `<image>:<sha>` already exists and skips the build if so, which makes a CI re-run harmless.

## Releasing from your own machine

Needs Docker with buildx and a clean checkout of the commit to release.

1. Log in once, yourself, with a token that has `write:packages`:
   ```sh
   echo <token> | docker login ghcr.io -u <owner> --password-stdin
   ```
   The script never reads, prints or stores the token. It only checks that credentials for `ghcr.io` exist.
2. Run the same checks CI runs, as far as possible locally:
   ```sh
   make ci-local
   ```
   This runs `make check` and `make test`. It skips `make test-int` (run it with `make db-up` if you want it), the check that generated code is committed (`make gen`, then `git diff`), and the `modulo-dbq` test databases and test S3.
3. Release the commit that is checked out:
   ```sh
   make release            # DRY_RUN=1 make release prints the commands only
   ```
   It refuses a dirty tree, builds the same images with the same Dockerfiles, contexts and `VERSION=<sha>` build arg as the workflow for `linux/amd64`, and pushes `:<sha>` (and `:main` when the commit is the tip of local `main`). It then prints `image@digest` for each image; use the `modulo-dbq` one for `DBQ_IMAGE` pins; the script checks that each pair has one digest.

To deploy a released commit, pass its full sha on the command line (unless it is pinned in `.env`): `MODULO_TAG=<sha> docker compose run --rm migrate`, then `MODULO_TAG=<sha> docker compose up -d panel agent`.

Set `REGISTRY_OWNER` to push to a different owner. If you change the image list in `release.yml`, change `IMAGES` in `scripts/release-local.sh` too.

Do not release from your machine and from Actions for the same commit unless you mean to: the later push overwrites the tag with an equivalent but not bit-identical image, so pin by digest if you need that.

## First-time Garage setup

Crates (S3 buckets) are served by the `garage` service. Before the first `up` of a stack that includes it, run this on the server, after `deploy/setup-agent-secrets.sh`:

```sh
sudo bash deploy/setup-garage-secrets.sh
```

It is idempotent and never prints secrets. It creates `/opt/modulo/secrets/garage/{rpc-secret,admin-token,metrics-token}` owned by uid 10003 with mode 400 (the folder is mode 700), and copies the admin token for the agent to `/opt/modulo/secrets/agent/garage-admin-token`. If the folder is missing when you run `up`, Docker creates it as root and Garage won't start.

What the service is:

- **Service `garage`** (pinned image, uid 10003, all capabilities dropped, read-only root, 256 MB memory, 1 CPU). No published port. It is only on `modulo_storage` (an `internal` network that Traefik and the agent also join); it is on no `proj_` network.
- **Volumes** `modulo-garage-meta` (SQLite metadata) and `modulo-garage-data` (objects). `agent-volumes-init` chowns them to 10003.
- **Agent variables:** `GARAGE_ADMIN_URL`, `GARAGE_ADMIN_TOKEN_FILE`, `GARAGE_S3_URL`, `GARAGE_DATA_VOLUME`, `CRATES_FREE_FLOOR_GB`. An empty `GARAGE_ADMIN_URL` disables crates.
- **Route:** the agent writes `s3.<domain>` to Traefik's dynamic directory once a crate exists (routes come only from the database). `s3` is a reserved app name. No DNS or tunnel change is needed when Cloudflare already sends every subdomain to the tunnel.
- **Cloudflare caps a request body at 100 MB.** The panel uploads big files in 16 MiB parts, so the browser is fine; an app that sends one huge PUT through `s3.<domain>` will be refused, so use multipart in the SDK.
- **No backups of crates.** A disk failure loses the files. The system database backup holds only crate records (and sealed keys); after a restore the buckets come back empty and reconcile recreates them.

After `docker compose up -d`, check: `docker compose ps garage` is healthy, `docker port modulo-garage-1` prints nothing, and `docker stats --no-stream modulo-garage-1` is well under 256 MB.
