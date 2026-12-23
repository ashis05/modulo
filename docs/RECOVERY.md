# Recovering Modulo on a fresh machine

Try this runbook on a throwaway machine before you need it. It has been exercised with Docker-in-Docker and MinIO in place of R2; the Cloudflare tunnel reconnect step needs a real token and has not been exercised.

> **Names in this document.** The stack folder is `/opt/stacks/modulo`, the secrets live in `/opt/modulo/...`, volumes are `modulo-*`, the Postgres role and database are `modulo`, the private key files are `modulo-system-db.key` and `modulo-system-keys.key`. `<bucket>` is the R2 bucket your system backups go to.

You need exactly four things:

1. The private age key `modulo-system-db.key` (decrypts the database dump and the route files).
2. The private age key `modulo-system-keys.key` (decrypts the key bundle and the install bundle).
3. An R2 API token that can read the `<bucket>` bucket (and the S3 endpoint `https://<account-id>.r2.cloudflarestorage.com`).
4. This repo (`git clone https://github.com/ashis05/modulo`), on a fresh Linux host with internet access (the steps assume Debian 13).

Nothing else from the old host is needed. If the two private keys are gone, the backups cannot be read by anyone, you included.

## Object layout

`<P>` is the prefix set in the panel (empty, or ending with `/`). `<ts>` is the UTC time the backup started, `YYYYMMDDTHHMMSSZ`. Every object is `tar | gzip | age` (the database object is `pg_dump | gzip | age`). The agent code and `scripts/system-install-bundle.sh` must follow this table.

| Object key | Contents (before gzip and age) | Encrypted to | Written by |
|---|---|---|---|
| `<P>system/db/<ts>.sql.gz.age` | `pg_dump` plain SQL of Modulo's database (`modulo`), without the data of `db_dump_chunks`, `db_results`, `obs_results` | `age_recipient_db` (decrypt with `modulo-system-db.key`) | agent, daily 22:30 UTC |
| `<P>system/keys/<ts>.tar.gz.age` | tar with `keys/` (the agent's sealing keypair files from `/var/lib/modulo`) and `secrets/` (the agent's `/run/secrets` files: `db-password`, `github-app-id`, `github-app-private-key.pem`, `registry-password`, and `cf-api-token` / `cf-tunnel-token` when present) | `age_recipient_keys` (`modulo-system-keys.key`) | agent, daily |
| `<P>system/routes/<ts>.tar.gz.age` | tar with `dynamic/` (the `modulo-traefik-dynamic` volume: `panel.yml` and the per-app route files). A convenience only: `reconcile` rebuilds routes from the database | `age_recipient_db` | agent, daily |
| `<P>system/install/<ts>.tar.gz.age` | tar, paths relative to `/`: `opt/stacks/modulo/.env`, `compose.yml`, `buildkitd.toml`, `traefik/`, `garage/`, `opt/stacks/cloudflared/` (tunnel token), the whole `opt/modulo/secrets/` (including `panel/`, Better Auth secret, webhook secret), `opt/modulo/registry-auth/` | `age_recipient_keys` | **you**, `scripts/system-install-bundle.sh` |

The newest `<ts>` of each kind is the one to restore. Retention: 7 daily and 4 weekly for the first three kinds; install bundles are never pruned by Modulo.

## What is lost

Not in any system backup, and gone with the old machine:

- **Managed databases (project databases).** Their data comes back only from each project's own backups (the per-database backups, also in R2 under `<P>projects/...`). A project without backups loses its data. Their containers and volumes are recreated empty by step 12 and filled by step 13.
- Built images, the registry's contents, the build cache (rebuilt from GitHub on redeploy).
- Build logs and runtime logs older than what the database holds, and metrics history.
- Running app containers (recreated by redeploying).
- Anything written after the newest system backup (up to 24 hours of database changes: new deployments, env var edits, new apps).
- Anything else that ran on the old host. It is outside Modulo's backups, so restore it from its own.

## Which keys to keep, and where

| Item | Keep in | Never in |
|---|---|---|
| `modulo-system-db.key` and `modulo-system-keys.key` (private) | The password manager **and** one offline copy (USB stick or paper in a safe place). Keep the two keys in different places if you can: then one theft does not open the database dump and the sealing key together | the server, the repo, the R2 bucket, chat |
| The R2 token for `<bucket>` | Password manager | the install bundle (a token inside the bucket it unlocks is no help when it is lost) |
| The age public keys | anywhere, they are public | |

The two keys are the only things a total loss of the server cannot recover. Check once a quarter that the offline copy still decrypts something (step "Verify the keys" below).

## When to re-run the install bundle

The agent backs up the database and its own keys by itself. It cannot read host files, so **you** run the install script on the server after any of:

- an edit to `/opt/stacks/modulo/.env` or `compose.yml` (a new pinned image, `CF_CONFIGURED`, `MODULO_ADMINS`, any setting),
- a change to the Traefik static config (`/opt/stacks/modulo/traefik/traefik.yml`), to `buildkitd.toml` or to `garage/garage.toml`,
- a rotated or added file under `/opt/modulo/secrets` (Better Auth secret, webhook secret, GitHub App key, Cloudflare tokens),
- a change to the cloudflared stack or its tunnel token,
- a new tunnel or new Cloudflare account.

```bash
cd /opt/stacks/modulo   # or wherever the repo is checked out
sudo ./scripts/system-install-bundle.sh \
  --recipient-file ~/modulo-system-keys.pub \
  --bucket <bucket> \
  --endpoint https://<account-id>.r2.cloudflarestorage.com [--prefix <P>]
```

`--dry-run` lists the paths. It asks for the R2 key id and secret on the terminal. Stale bundle = a rebuilt Modulo with old settings, so do it before you forget.

## Runbook

Run on the new machine as a normal sudo user unless a step says otherwise. Replace `<P>`, `<ts>`, `<account-id>`, `<bucket>`.

### 0. Prepare your laptop or the new host

Put the two private keys and the R2 token where you can paste them. On the **new host** the private keys are needed only for the next few steps; delete them in step 16.

```bash
sudo apt-get update && sudo apt-get install -y age awscli git curl ca-certificates
mkdir -p ~/recover && cd ~/recover
install -m 600 /path/to/modulo-system-db.key   ./db.key
install -m 600 /path/to/modulo-system-keys.key ./keys.key
```

### 1. Install Docker (Debian 13)

```bash
curl -fsSL https://get.docker.com | sudo sh
sudo usermod -aG docker "$USER"   # log out and back in, or use `sudo docker` below
docker version && docker compose version
```

### 2. Clone the repo

```bash
sudo install -d -o "$USER" /opt/stacks
git clone https://github.com/ashis05/modulo.git ~/modulo-src
```

### 3. Point the AWS CLI at R2 (no config file)

```bash
read -rp 'R2 access key id: ' AWS_ACCESS_KEY_ID; read -rsp 'R2 secret: ' AWS_SECRET_ACCESS_KEY; echo
export AWS_ACCESS_KEY_ID AWS_SECRET_ACCESS_KEY AWS_DEFAULT_REGION=auto \
  AWS_REQUEST_CHECKSUM_CALCULATION=when_required AWS_RESPONSE_CHECKSUM_VALIDATION=when_required
EP=https://<account-id>.r2.cloudflarestorage.com; B=<bucket>; P=''   # P = the panel's prefix, e.g. modulo/
s3() { aws s3 "$@" --endpoint-url "$EP"; }
s3 ls "s3://$B/${P}system/" --recursive | sort -k4 | tail -20
```

Pick the newest object of each kind (see the Object layout table) and set:

```bash
DB_OBJ=${P}system/db/<ts>.sql.gz.age
KEYS_OBJ=${P}system/keys/<ts>.tar.gz.age
INSTALL_OBJ=${P}system/install/<ts>.tar.gz.age
```

### 4. Restore the install bundle (settings and secrets)

```bash
s3 cp "s3://$B/$INSTALL_OBJ" - | age -d -i keys.key | sudo tar -xzf - -C / --numeric-owner
sudo ls -la /opt/stacks/modulo /opt/modulo/secrets /opt/stacks/cloudflared   # -a: .env is a dotfile
# The files come back with the owner ids they had on the old server. Make the stack folders yours so
# `docker compose` can read the mode-600 .env (the secrets folder stays root-only).
sudo chown -R "$USER": /opt/stacks/modulo /opt/stacks/cloudflared
ls -la /opt/stacks/modulo/buildkitd.toml   # must be a FILE
```

If `buildkitd.toml` or `garage/` is missing from the bundle, copy it from the repo before the first `up`: `cp -r ~/modulo-src/deploy/buildkitd.toml ~/modulo-src/deploy/garage /opt/stacks/modulo/`. Without `buildkitd.toml` Docker creates an empty *directory* of that name and buildkitd crash-loops; fix with `sudo rmdir /opt/stacks/modulo/buildkitd.toml`, the copy, then `docker compose up -d --force-recreate buildkitd`.

This recreates `/opt/stacks/modulo/{.env,compose.yml,buildkitd.toml,traefik/,garage/}`, `/opt/modulo/secrets/` (with the right owners: root, and uid 10001/10002 for the `panel/` and `agent/` folders), `/opt/modulo/registry-auth/` and `/opt/stacks/cloudflared/`. Use `tar -tzf` first (same pipe, `-t` instead of `-x`) if you want to read the list before writing.

If the secrets folder does not have mode 700 root:root afterwards: `sudo chown root:root /opt/modulo/secrets && sudo chmod 700 /opt/modulo/secrets`.

### 5. Restore the key bundle (the agent's sealing key)

```bash
mkdir -p keysbundle && s3 cp "s3://$B/$KEYS_OBJ" - | age -d -i keys.key | tar -xzf - -C keysbundle
ls -l keysbundle/keys keysbundle/secrets
```

`keysbundle/secrets/` must match what is already under `/opt/modulo/secrets/agent/` from step 4. If it differs, the key bundle (newer, written daily) wins for the agent's files: `sudo install -m 400 -o 10002 -g 10002 keysbundle/secrets/<file> /opt/modulo/secrets/agent/<file>`.

Create the volume and put the sealing key in it. **This is the key that decrypts every stored env var.** If it is wrong, every secret in the database is unreadable.

```bash
docker volume create modulo-agent-keys
docker run --rm -v modulo-agent-keys:/keys -v "$PWD/keysbundle/keys:/src:ro" debian:13-slim \
  sh -c 'cp -a /src/. /keys/ && chown -R 10002:10002 /keys && chmod 700 /keys && ls -l /keys'
```

(The stack's `agent-volumes-init` sets these same owners on every start; doing it now just lets the agent find its key.)

### 6. Create the external network and pull the images

```bash
# The panel router and Traefik trust 172.28.0.0/16 as the modulo_edge subnet.
docker network create --subnet 172.28.0.0/16 modulo_edge
cd /opt/stacks/modulo
grep -E '^(MODULO_TAG|CONNECTOR_IMAGE|DBQ_IMAGE|DBGATE_IMAGE|DOCKER_GID)' .env
```

**Set the Docker group id.** `compose.yml` gives the agent the host's `docker` group so it can use the socket, and reads the number from `DOCKER_GID` in `.env`. A new host usually has a different one. With the wrong id the agent starts but every Docker call fails with `permission denied while trying to connect to the docker API`.

```bash
getent group docker | cut -d: -f3    # set DOCKER_GID in .env to this number
grep -n group_add compose.yml        # if this holds a fixed number instead of DOCKER_GID, edit it there
```

(`1000`, the second entry, is buildkitd's socket group inside its own volume; leave it.)

Pick the image tag. If `.env` pins one, use it; otherwise use the newest `main` commit that CI built, and set `MODULO_TAG=<full sha>` (the database dump is only safe to restore under an image whose migrations are at least as new as the dump's: the newest build is always fine).

```bash
export MODULO_TAG=<full sha>
docker compose pull
```

**Install the host firewall** before any app or build runs. It is not part of the install bundle.

```bash
sudo apt-get install -y nftables
sudo install -D -m 644 ~/modulo-src/deploy/firewall/modulo-firewall.nft /etc/modulo/firewall.nft
sudo install -m 644 ~/modulo-src/deploy/firewall/modulo-firewall.service /etc/systemd/system/
sudo systemctl daemon-reload && sudo systemctl enable --now modulo-firewall.service
```

### 7. Start Postgres alone

```bash
docker compose up -d db
docker compose ps db        # wait until it is healthy
```

A new, empty `modulo` database now exists (the db container creates it from `POSTGRES_DB` on first start, using `/opt/modulo/secrets/db-password`).

### 8. Restore the database dump

The dump is plain SQL, so it replays into the empty database:

```bash
s3 cp "s3://$B/$DB_OBJ" - | age -d -i ~/recover/db.key | gunzip \
  | docker compose exec -T db psql -U modulo -d modulo -v ON_ERROR_STOP=1 --single-transaction -q
```

The dump holds no roles and needs none: every object is owned by `modulo`, which the `db` container creates from `POSTGRES_USER`. Expect a stream of `setval` result tables on screen at the end; that is normal.

Check:

```bash
docker compose exec db psql -U modulo -d modulo -c 'select count(*) as apps from apps' -c 'select count(*) as projects from projects'
```

### 9. Run migrations

```bash
docker compose run --rm migrate
```

A dump from the current schema reports nothing to do; a dump from an older schema moves forward to the image's version. Never edit a migration to make this pass.

### 10. Start the stack

```bash
docker compose up -d
docker compose ps
docker compose logs --tail 50 agent panel
```

The agent queues a `reconcile` job when it starts (and hourly). What it does about routes, exactly:

- **Custom-domain routes** (`dom-<app>.yml`, one per app with an active custom domain) are rewritten from the `domains` table. They come back by themselves; you do **not** need the routes object for them.
- **App routes** (`app-<app>.yml`, `<app>-app.example.com`) are written only by a deploy. Reconcile never creates one, it rewrites an existing one in the current format (same target), and it removes one whose app is gone. After a restore they come back when each app is redeployed (step 14), not before; until then `<app>-app.example.com` answers 404.
- `panel.yml` is re-seeded from the repo files in `traefik/dynamic` on every `up`.

The routes object is therefore only a convenience: its `app-*.yml` files would point at containers that do not exist yet. If you still want it (for example to read what the old routes were), list it with `... | age -d -i ~/recover/db.key | tar -tzvf -`. To put it into the volume: `... | docker run --rm -i -v modulo-traefik-dynamic:/d debian:13-slim tar -xzf - -C /d --strip-components=1`, and let reconcile correct it.

If `docker compose logs agent` shows `permission denied while trying to connect to the docker API`, the group id of step 6 is wrong. Fix it and `docker compose up -d --force-recreate agent`. The first start of a restored agent also runs one extra system backup (the dump contains the job that was running when it was taken); that is harmless.

### 11. Bring the tunnel back

```bash
cd /opt/stacks/cloudflared && docker compose up -d
docker logs --tail 20 $(docker compose ps -q | head -1)   # expect "Registered tunnel connection"
```

The restored token reconnects the **same** tunnel, so DNS and the Cloudflare public hostnames (`modulo.example.com`, `*.example.com`, custom domains) already point at it. If Cloudflare reports the tunnel as deleted or the token as revoked, create a new tunnel in Zero Trust, put its token in the cloudflared stack, and re-add the public hostnames to `http://traefik:80` (specific hostnames above the wildcard). The tunnel container must be on `modulo_edge` (the install bundle's compose file already says so).

Modulo's compose file does not include `cloudflared`: run it as its own stack (by default `/opt/stacks/cloudflared`, with the tunnel token in a mode-600 `.env` there), joined to `modulo_edge`.

### 12. Managed databases

After `reconcile`, each database row shows `error` ("data volume is missing"): that is expected, because the volumes were not backed up with the system. Do not retry it. For each one, open the database's **Backups** tab (it is shown for a database in `error`), press **Restore** on the newest finished backup, paste that project's private key and type `restore`. Modulo checks the file and key first, then creates a new database `<name>-restore-<id>` and loads the backup into it in one transaction (your data is never half-applied); a failed attempt removes its scratch database and retries, up to 3 times. Then link the apps to the new database (Databases page, Link app) and redeploy them. Delete the old `error` row when everything works. Only Postgres can be restored this way; Redis backups restore by hand (`age -d` the `.rdb.age` into a stopped Redis's data directory). Restoring over the same database is not offered.

### 13. Restore project databases, in this order

Do the platform first, then the projects that others depend on. For each project:

1. Sign in to the panel (`https://modulo.example.com`), open the project, then its database, then **Backups**.
2. The backup list is read from R2 with the project's own bucket and age key, so it appears if the project has backups configured (the database's settings are in the restored Modulo database). Pick the newest, enter the project's age **private** key when asked (the browser decrypts it; it is not sent anywhere), and restore.
3. Order: databases that other projects read first (shared data, auth), then the rest; start the apps that use a database only after its restore finishes.
4. A project with no backups stays empty. Tell its owner.

Project age keys belong to the projects' owners, not to this runbook. Without a project's key its backups cannot be restored.

### 14. Redeploy the apps

Images were not backed up. For each app: panel, then the app, then **Redeploy** (Railpack rebuilds from GitHub; one build at a time, so this takes a while). Nothing starts an app by itself (reconcile never starts one), and the registry is empty, so every app needs this. A redeploy also writes the app's `app-<app>.yml` route.

### 15. Verify

- **Panel sign-in.** Open `https://modulo.example.com` and sign in with GitHub. This needs the Better Auth secret and GitHub OAuth app values restored in step 4; if sign-in fails with a secret or callback error, compare `/opt/modulo/secrets/panel/*` and `.env`.
- **Projects exist.** The project list matches what you expect (names, members, roles).
- **An env var decrypts.** Pick any app with an env var, deploy it (or any small test app), and check the container sees the value (for example its page or its runtime log prints a non-secret derived value). A deploy that fails with a decrypt error means the sealing key in `modulo-agent-keys` is wrong: redo step 5 with the right key bundle. Never display a secret in the panel (write-only); verify through the app's behaviour.
- **Routes are rebuilt.** `docker run --rm -v modulo-traefik-dynamic:/d debian:13-slim ls -l /d` lists `panel.yml`, a `dom-<app>.yml` for each app with an active custom domain (rebuilt by reconcile from the database, even with an empty volume and no routes object), and an `app-<app>.yml` for each app **after it was redeployed** (step 14). Then `curl -sI https://<app>-app.example.com` answers. To re-prove that reconcile alone rebuilds the custom-domain files: delete one `dom-*.yml` from the volume and restart the agent; it comes back.
- **No leaks.** `docker ps --format '{{.Ports}}'` shows only `127.0.0.1:5000` (the registry) and nothing on `0.0.0.0`.
- **Verify the keys.** The private keys decrypt both of the newest objects (steps 4 and 8 already prove this). Do the same every quarter from the offline copy.

### 16. Clean up

```bash
shred -u ~/recover/db.key ~/recover/keys.key 2>/dev/null || rm -f ~/recover/db.key ~/recover/keys.key
rm -rf ~/recover/keysbundle
unset AWS_ACCESS_KEY_ID AWS_SECRET_ACCESS_KEY
```

The private keys must not stay on the host. Then run `scripts/system-install-bundle.sh` once so the bundle matches the rebuilt machine, and trigger "Run now" on the System backups page to confirm the daily backup works from the new machine.

## Failure notes

- **`docker compose` says it cannot read `.env`.** The stack folder is still owned by the old ids from the bundle. `sudo chown -R "$USER": /opt/stacks/modulo /opt/stacks/cloudflared` (step 4).
- **buildkitd restarts in a loop and `/opt/stacks/modulo/buildkitd.toml` is a directory.** The bundle had no `buildkitd.toml`. See step 4.

- **Decrypt says "no identity matched".** You used the wrong key: database and routes objects need `db.key`; keys and install objects need `keys.key`.
- **Restore into `db` fails halfway.** `--single-transaction` rolled it back. `docker compose down -v db`, bring `db` up again (step 7) and retry; do not patch the dump.
- **Panel returns 404 to everyone.** The `modulo_edge` subnet differs from the one Traefik trusts. Fix `ClientIP(...)` in `traefik/dynamic/panel.yml` and `forwardedHeaders.trustedIPs` in `traefik/traefik.yml` to the new subnet, or recreate `modulo_edge` with `--subnet 172.28.0.0/16`.

## Restoring a project backup without Modulo (laptop)

A project backup is a plain file: `pg_dump` output, gzipped, then encrypted with [age](https://age-encryption.org) to the project's public key. Nothing about it needs Modulo. You need three things:

1. **The private key** for the backup (`AGE-SECRET-KEY-1...`), saved when the key was made. Modulo never had it and cannot recover it. The key file looks like this (the same layout `age-keygen` writes):

   ```
   # created: 2026-01-01T10:00:00Z
   # public key: age1...
   AGE-SECRET-KEY-1...
   ```
2. **The backup file** from your bucket. The path is `<prefix><project>/<database>/<kind>/<UTC time>-<id>.sql.gz.age` (default prefix `modulo/`). Any S3 tool works.
3. **A Postgres** to load it into, and the `age`, `gunzip` and `psql` programs.

Which key opens which backup: every backup is stamped with the fingerprint of the key it was encrypted to (shown on the database's Backups tab and the project's Backups page). If you replaced the key later, older backups still need the older private key.

### Steps

```sh
# 1. Download the file (aws cli shown; R2 needs the endpoint of your account).
aws s3 cp --endpoint-url https://<account-id>.r2.cloudflarestorage.com \
  s3://<bucket>/modulo/<project>/<database>/daily/<file>.sql.gz.age backup.sql.gz.age

# 2. Make an empty database to load it into.
createdb -h <host> -U <user> restored

# 3. Decrypt, unzip and load, in one pipe. Nothing plaintext touches the disk.
age -d -i key.txt backup.sql.gz.age | gunzip | psql -h <host> -U <user> -d restored \
  --single-transaction --set ON_ERROR_STOP=1
```

`--single-transaction --set ON_ERROR_STOP=1` makes the load all or nothing: if any statement fails, nothing is applied. The dump was made with `--no-owner --no-acl`, so it loads under any user. It needs a Postgres of the same major version or newer than the one that made it (the Backups list shows the engine version).

To read the SQL first: `age -d -i key.txt backup.sql.gz.age | gunzip | less`.

### Checking a file is the one Modulo uploaded

The list on the Backups tab does not show the hash, but the agent checks it on every restore. On a laptop, `age` alone tells you the file is intact: any changed or cut byte fails with an authentication error, and a wrong key fails with "no identity matched any of the recipients".

### Redis backups

A Redis backup (`.rdb.age`) is `age -d -i key.txt backup.rdb.age > dump.rdb`: put `dump.rdb` in the data directory of a stopped Redis of the same major version (or newer) and start it. Modulo does not restore Redis backups from the panel yet.

### Restoring with Modulo (scratch database)

On the database's Backups tab, press Restore on a finished backup, paste the private key and type `restore`. Modulo checks the file and the key first, then creates a new database named `<database>-restore-<8 hex>` and loads the backup into it in one transaction. Your live database is not touched. A wrong key, a damaged file or a failed load leaves nothing half-restored.
