<p align="center">
  <picture>
    <source media="(max-width: 600px)" srcset="docs/readme/modulo-mobile.svg">
    <img src="docs/readme/modulo.svg" alt="Modulo: a self-hosted deploy platform you can safely share. Push to GitHub, Modulo builds it, runs it hardened and routes it on your domain." width="100%">
  </picture>
</p>

<p align="center"><b>Self-hosted, Vercel-style deploys for a small team. Push to GitHub, get a running app.</b></p>

<p align="center">
  <a href="https://github.com/ashis05/modulo/blob/main/LICENSE"><img alt="License: MIT" src="https://img.shields.io/badge/license-MIT-ff5b35"></a>
  <img alt="Panel: TypeScript" src="https://img.shields.io/badge/panel-TypeScript-121212">
  <img alt="Agent: Go" src="https://img.shields.io/badge/agent-Go-121212">
  <img alt="Status: early" src="https://img.shields.io/badge/status-early-121212">
</p>

<p align="center">
  <a href="#what-is-modulo">What is Modulo?</a> ·
  <a href="#features">Features</a> ·
  <a href="#how-it-works">How it works</a> ·
  <a href="#quick-start">Quick start</a> ·
  <a href="#moduloyml">modulo.yml</a> ·
  <a href="#configuration">Configuration</a> ·
  <a href="#development">Development</a>
</p>

---

## What is Modulo?

**Modulo is a deploy platform you run on your own server.** Connect a GitHub repository and Modulo builds it, runs it as a hardened container, routes it on your domain, and shows logs and metrics in one panel.

It is built for a few people sharing one machine: you, a teammate, some friends. Nothing on the host is exposed to the internet. All traffic comes in through a Cloudflare tunnel, and the web panel never has access to Docker.

<details>
<summary><b>Screenshots</b></summary>
<br>
<table>
<tr>
<td align="center" width="50%"><img src="docs/readme/shots/signin.jpg" alt="Sign in with GitHub" width="100%"><br><sub>Sign in</sub></td>
<td align="center" width="50%"><img src="docs/readme/shots/app-deployments.jpg" alt="An app with its deployments list" width="100%"><br><sub>Deployments</sub></td>
</tr>
<tr>
<td align="center" width="50%"><img src="docs/readme/shots/build-log.jpg" alt="Live build log" width="100%"><br><sub>Live build log</sub></td>
<td align="center" width="50%"><img src="docs/readme/shots/database.jpg" alt="A database page with the table browser" width="100%"><br><sub>Database browser</sub></td>
</tr>
</table>
</details>

## Features

- **Deploy on push.** Install the GitHub App on a repo, push to the production branch, and Modulo builds and deploys. It uses your `Dockerfile`, or [Railpack](https://railpack.com) auto-detection when there is none.
- **One-click rollback.** Recent images are kept; promote an older deployment from the panel.
- **Hardened containers.** Non-root, all capabilities dropped, `no-new-privileges`, process, CPU and memory limits, each app on its own private network.
- **Subdomains and custom domains.** Every app gets `<app>-app.<your-domain>`. Custom domains work through Cloudflare for SaaS, or by connecting a Cloudflare account for wildcards and apex domains. Routing is Traefik, reached through `cloudflared`.
- **Logs and metrics.** Live build and runtime logs, crash and out-of-memory detection, and optional searchable history (Loki) and charts (Prometheus, cAdvisor).
- **Managed databases.** One-click Postgres and Redis per project, with the connection URL injected as an environment variable, plus a built-in table browser.
- **Secrets.** Environment variables are encrypted and write-only: the panel never shows a value back.
- **Release command and migrations.** An app can run a command such as `npx prisma migrate deploy` on every deploy, before the new version starts; a failure keeps the old version serving. Encrypted snapshots of linked Postgres databases are taken first, and an admin can undo the last migration or restore a snapshot from the app's Migrations tab.
- **Crates (S3 storage).** Private, per-project S3-compatible buckets on the same server (Garage). Link a crate to an app and it gets scoped keys as environment variables; browse, upload (large files in parts), preview and download from the panel. Quotas per crate. There are no backups of crates.
- **Backups.** Scheduled, encrypted database backups to a bucket you own, with restore from the panel.
- **`modulo.yml`.** An optional file in your repo declares apps, databases and crates.
- **Roles and approvals.** Owner, admin, developer and viewer per project, a sign-in allow and block list, an audit log, and an approval step: a push by someone who cannot approve waits for a project admin, and so does a `modulo.yml` change.

Only production deploys exist. There are no pull-request previews.

## How it works

Two halves with one database between them.

```
 Browser / GitHub webhooks
          |
   Cloudflare edge
          |
     cloudflared   (outbound tunnel, no open ports)
          |
       Traefik ----------------------+
          |                          |
    Modulo panel              your app containers
          |  jobs                    ^
          v                          | build, run, route
      Postgres <-------------->  Modulo agent ---> Docker
```

- **Panel** (TypeScript): a React app and a Hono API. It writes jobs to Postgres. It has no Docker socket and no Docker client.
- **Agent** (Go): the only process with Docker access. It claims jobs, builds with BuildKit and Railpack, runs containers, writes Traefik routes from the database, and manages databases and backups.
- **Postgres**: Modulo's own state. The schema is plain SQL migrations in `db/migrations`.

Security boundaries the code holds to: no container publishes a port (the local image registry listens on loopback only), secrets are sealed with the agent's public key, routes come only from the database, a hostname belongs to exactly one app, and the GitHub webhook checks its HMAC signature before anything else.

## Quick start

You need:

- a Linux host with systemd and nftables (4 GB of RAM minimum, 8 GB recommended), with `openssl` and `git`,
- Docker Engine 28.0 or later and Docker Compose 2.33.1 or later (Traefik's `gw_priority` in `deploy/compose.yml` needs them),
- a domain on Cloudflare,
- a GitHub account that can create a GitHub App.

Examples use `example.com` for your domain and `modulo.example.com` for the panel.

**1. Get the code and create the edge network.** Copy the contents of `deploy/` to `/opt/stacks/modulo`, the folder `scripts/system-install-bundle.sh` backs up by default, and run the later commands from there. (To use another folder, set `MODULO_STACK` when you run that script.) After updating the repo, copy the files again. The subnet matters: the Traefik config trusts exactly `172.28.0.0/16`. Run the `docker` commands in this guide as a user in the `docker` group (`sudo usermod -aG docker "$USER"`, then log in again); that group is root-equivalent.

```sh
git clone https://github.com/ashis05/modulo.git
sudo install -d -o "$USER" /opt/stacks /opt/stacks/modulo /opt/stacks/cloudflared
cp -r modulo/deploy/. /opt/stacks/modulo/
cd /opt/stacks/modulo
docker network create --subnet 172.28.0.0/16 modulo_edge
```

**2. Cloudflare tunnel.** In Cloudflare Zero Trust, create a tunnel and note its token and id. Add public hostnames pointing at `http://traefik:80` for `modulo.example.com`, (for custom domains) `edge.example.com`, and last the wildcard `*.example.com`. The dashboard may not create a DNS record for the wildcard: if it does not, add a proxied `CNAME` named `*` with target `<tunnel-id>.cfargotunnel.com` in the zone's DNS settings.

Run `cloudflared` as its own stack on the `modulo_edge` network. Save this as `/opt/stacks/cloudflared/compose.yml` (pin an image version if you prefer):

```yaml
services:
  cloudflared:
    image: cloudflare/cloudflared:latest
    restart: unless-stopped
    command: tunnel --no-autoupdate run
    environment:
      TUNNEL_TOKEN: ${TUNNEL_TOKEN:?set TUNNEL_TOKEN in .env}
    networks: [modulo_edge]

networks:
  modulo_edge:
    external: true
```

Put the token in `/opt/stacks/cloudflared/.env` as `TUNNEL_TOKEN=...`, readable only by you, then start it:

```sh
cd /opt/stacks/cloudflared
(umask 077; read -rsp 'Tunnel token: ' t; printf 'TUNNEL_TOKEN=%s\n' "$t" > .env)
docker compose up -d
cd /opt/stacks/modulo
```

**3. GitHub App.** Create one with callback URL `https://modulo.example.com/api/auth/callback/github`, webhook URL `https://modulo.example.com/api/github/webhook`, and a webhook secret. Repository permissions: Contents (read), Metadata (read), Commit statuses (read and write), Deployments (read and write). Account permission: Email addresses (read). Subscribe to the `push` event; GitHub sends the `installation` and `installation_repositories` events to every App on its own, and Modulo uses all three. Note the App id, client id and slug, then generate a client secret and a private key.

**4. Secrets.** The stack reads secrets from files under `/opt/modulo`. Copy the App's private key to the server first (with `scp`, for example) and use its full path below. Create the secrets only you can provide, in a root shell:

```sh
sudo -i
umask 077
install -d -m 700 /opt/modulo/secrets
install -d -m 700 -o 10001 -g 10001 /opt/modulo/secrets/panel
cd /opt/modulo/secrets

openssl rand -hex 32 | tr -d '\n' > db-password
cp db-password panel/db-password
openssl rand -hex 32 | tr -d '\n' > panel/better-auth-secret
openssl rand -hex 32 | tr -d '\n' > panel/github-webhook-secret   # or paste the one you set on the App

printf %s 'YOUR_CLIENT_ID' > panel/github-client-id
read -rsp 'Client secret: ' v; printf %s "$v" > panel/github-client-secret; unset v
printf %s 'YOUR_APP_ID' > app-id
cp /path/to/your-app.private-key.pem private-key.pem

chown 10001:10001 panel/*
chmod 400 panel/*
exit
```

Set the GitHub App's webhook secret to the content of `panel/github-webhook-secret`. Then let the two setup scripts make the rest (the registry password and its `htpasswd`, the agent's copies, and the Garage secrets). They are safe to run again and never print a secret.

```sh
sudo bash setup-agent-secrets.sh
sudo bash setup-garage-secrets.sh
```

Image builds need unprivileged user namespaces. If the first script's summary says `User namespaces: ... NOT OK`, save the keys it suggests in `/etc/sysctl.d/99-modulo.conf`, one per line, and load the file with `sudo sysctl -p /etc/sysctl.d/99-modulo.conf`. With all three keys it reads:

```ini
kernel.unprivileged_userns_clone=1
user.max_user_namespaces=28633
kernel.apparmor_restrict_unprivileged_userns=0
```

Keep only the keys your kernel has; the AppArmor one exists only on some kernels.

**5. Configure.** Copy the example and edit it. Compose refuses to start if a required variable is missing.

```sh
cp .env.example .env
getent group docker | cut -d: -f3    # put this number in DOCKER_GID
```

The required variables are `MODULO_PANEL_HOST`, `MODULO_ADMINS`, `APP_DOMAIN`, `DOCKER_GID` and these two, which must be set even if you do not use the feature:

- `CF_FALLBACK_ORIGIN`: the hostname custom domains point at (step 2). Without custom domains, set `edge.example.com` with your own domain.
- `OBS_HOST_LABEL`: the `host` label your log shipper puts on every line in Loki. It is only used when `LOKI_URL` is set; without Loki any non-empty value works, for example `unused`.

Also set `GITHUB_APP_SLUG` to your App's slug (step 3). The stack starts without it, but the panel then has no link for installing the App.

**6. Install the host firewall. This step is required.** Modulo builds and runs code from your repositories. Without the firewall those containers can open connections to services on the host itself (SSH, for example), your LAN, other Docker networks, your VPN and cloud metadata addresses.

```sh
sudo install -D -m 644 firewall/modulo-firewall.nft /etc/modulo/firewall.nft
sudo install -m 644 firewall/modulo-firewall.service /etc/systemd/system/
sudo systemctl daemon-reload
sudo systemctl enable --now modulo-firewall.service
```

Know its limits: the rules cover IPv4 only, and build and app containers are **not** blocked from `10.0.0.0/8` addresses (Modulo's own networks are there), so a LAN that uses `10.x` is not protected. The header of [`deploy/firewall/modulo-firewall.nft`](deploy/firewall/modulo-firewall.nft) explains the rules. `make probe`, run from the root of the cloned repository, checks container isolation. It needs `make` and Go 1.27.1 or later (an older Go with `GOTOOLCHAIN=auto` downloads it), and takes 10 minutes or more. It tests the firewall only when you ask it to, with the addresses of your host: `PROBE_FIREWALL=1 PROBE_HOST_IPS="<LAN IP> <VPN IP>" make probe`.

**7. Start.**

```sh
docker compose pull
docker compose run --rm migrate
docker compose up -d
```

Then tell the panel which proxy to believe for client addresses. Without this every visitor shares one rate limit.

```sh
docker network inspect modulo_web --format '{{(index .IPAM.Config 0).Subnet}}'
# add TRUSTED_PROXIES=<that subnet> to .env, then:
docker compose up -d panel
```

**8. Sign in** at `https://modulo.example.com` with GitHub as a listed admin, create a project, install the GitHub App on a repo, create an app, and push.

The secret paths and volume names are set in `deploy/compose.yml`; change them there if your machine needs it. Optional features (database browser, custom domains, logs and metrics, desktop database access) are turned on with the variables in [`deploy/.env.example`](deploy/.env.example). [`docs/RECOVERY.md`](docs/RECOVERY.md) walks through rebuilding an install on a fresh machine. Step-by-step guides (getting started, frameworks, databases, `modulo.yml`) are in the panel under Docs.

## modulo.yml

Optional. A version 2 file at the repo root declares several apps and databases; a version 1 file in an app's root declares only databases.

```yaml
version: 2
apps:
  shop-api:
    root: services/api    # default "."
    port: 8080            # default 8080
    health: /healthz      # leave out for a TCP check
    memory: 512           # MB, 64 to 4096
    databases: [main]
    crates: [uploads]
databases:
  main: { type: postgres, version: 18, env: DATABASE_URL }
crates:
  uploads: { quota_mb: 2048, env_prefix: UPLOADS_S3_ }
```

App keys: `root`, `port`, `health`, `health_timeout`, `memory`, `cpu`, `read_only`, `databases`, `crates`, `release`, `release_timeout`, `rollback`. Crate keys: `quota_mb` (100 to 10240, default 5120; used when the crate is created) and `env_prefix` (default `S3_`). Limits: 16 KiB (8 KiB for version 1), 8 apps, 4 databases, 5 crates. An admin's push applies directly; a push by anyone else waits for admin approval. Environment variables and custom domains stay panel-only, the file cannot publish ports, mount volumes or add privileges, and databases and crates are never deleted by it.

## Configuration

Settings are environment variables on the `panel` and `agent` services in `deploy/compose.yml`; some read from `.env` (see `deploy/.env.example`). A `_FILE` suffix reads the value from a file (used for secrets). The common ones:

| Variable | Purpose |
|---|---|
| `APP_DOMAIN` | Domain apps are served under. Required in production. |
| `APP_HOST_TEMPLATE` | Where an app is served. Default `{app}-app.{zone}`; `{app}.{zone}` gives plain `<app>.<domain>`. |
| `GITHUB_APP_SLUG` | Slug of your GitHub App, used for the install link. |
| `MODULO_ADMINS` | Comma-separated GitHub logins who are platform admins. |
| `BETTER_AUTH_URL` | Public URL of the panel (panel service; written in compose). |
| `MAX_BUILDS` | Concurrent builds (agent; default 1). |
| `BUILD_TIMEOUT`, `DEPLOY_TIMEOUT` | Time limits (defaults 15 and 10 minutes). |
| `LOKI_URL`, `PROMETHEUS_URL` | Optional log history and metrics sources (agent). |
| `OBS_HOST_LABEL` | Value of the `host` label on your Loki log streams (required in compose; used by every log query). |
| `GARAGE_ADMIN_URL`, `GARAGE_ADMIN_TOKEN_FILE` | Garage admin API and its token file (agent). An empty `GARAGE_ADMIN_URL` turns crates off. |
| `GARAGE_S3_URL`, `GARAGE_DATA_VOLUME` | Garage S3 endpoint the agent uses, and the data volume it checks for free space (agent). |
| `CRATES_FREE_FLOOR_GB` | Free disk below which crate writes stop and unfinished uploads are aborted (agent). |
| `DOCKER_GID` | Group id of the host's `docker` group (required). |
| `TRUSTED_PROXIES` | Subnet of the proxy whose `CF-Connecting-IP` header the panel believes; empty means one shared rate limit. |
| `CSP_ENFORCE` | `1` enforces the Content-Security-Policy; by default it only reports. |
| `DBQ_IMAGE` | The database browser's helper image, pinned by digest; empty turns the browser off. |
| `MODULO_TAG` | Image tag to run (default `main`); pin a release with a full commit sha. Images are `ghcr.io/ashis05/modulo/{panel,migrate,agent,dbq,dbgate}`. |

The full list, including the Cloudflare settings, is in `deploy/compose.yml`.

## Backups

Backups go to a bucket you own, encrypted with an [age](https://age-encryption.org) key you hold, so Modulo cannot read them. Setup for Cloudflare R2 is in [`docs/BACKUPS-R2.md`](docs/BACKUPS-R2.md). Recovering Modulo on a new machine, and restoring a project backup without Modulo, are in [`docs/RECOVERY.md`](docs/RECOVERY.md).

## Development

You need Node with pnpm, Go, and Docker.

```sh
make dev       # local Postgres, migrations, Vite on :3000, Hono on :3001
make check     # Biome, tsc, gofmt, go vet
make test      # Vitest and go test
make test-int  # panel, agent and end-to-end tests on throwaway databases (run make db-up first)
make gen       # sqlc, tygo, drizzle pull
```

```
panel/         web app (Vite + React) and API (Hono)
agent/         Go agent: builds, containers, routes, databases, backups
contracts/     job payload structs; TypeScript types generated with tygo
db/migrations/ goose SQL migrations (SQL is the source of truth)
deploy/        compose stack and Traefik config
docs/          recovery, backups and release guides
```

Never edit generated files by hand, and never edit a migration that has already been applied; add a new one. Release steps are in [`docs/RELEASING.md`](docs/RELEASING.md).

## Status

Early. Modulo is changing quickly; expect rough edges. Issues and pull requests are welcome: see [`CONTRIBUTING.md`](CONTRIBUTING.md). Report security problems privately, as [`SECURITY.md`](SECURITY.md) describes.

## License

[MIT](LICENSE)
