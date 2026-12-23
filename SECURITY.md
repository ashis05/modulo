# Security

## Reporting a problem

Please do not open a public issue for a security problem. Use GitHub's private vulnerability reporting: on this repository, open the **Security** tab and choose **Report a vulnerability**. Say what you found, how to reproduce it and which commit you tested.

Modulo is early and has no separate release branches: fixes go to `main`.

## Security model

Modulo is meant for a small group of people who trust each other enough to run code on a shared server. It limits what each part can do:

- The panel (the web app and API) has no Docker socket and no Docker client. It writes jobs to Postgres.
- Only the agent mounts `docker.sock`.
- No container publishes a port, except the local image registry on `127.0.0.1:5000`. Traffic comes in through a Cloudflare tunnel and Traefik.
- App containers run as a non-root numeric user with all capabilities dropped, `no-new-privileges`, process, CPU and memory limits, and their own project network. The root filesystem is read-only unless the app turns that off.
- Secrets are sealed to the agent's public key and are write-only in the panel.
- Routes are written from the database, not from container labels, and a hostname belongs to exactly one app.
- The GitHub webhook checks its HMAC signature before using the payload.

## Known limits

Read these before you invite anyone.

- **The host firewall is required.** Without the rules in `deploy/firewall/`, build and app containers can reach the host, your LAN and your VPN. The rules cover IPv4 only, and build and app containers are not blocked from `10.0.0.0/8` addresses.
- **Builds are not isolated from each other's cache.** All projects share one BuildKit daemon and its cache, including cache mounts (`RUN --mount=type=cache`), so one project's build can influence another's.
- **Build steps and the build daemon.** BuildKit runs rootless, with seccomp and AppArmor unconfined and without the process sandbox. Whether a build step can reach the build daemon itself has not been tested.
- **Read-only database logins can read password hashes.** A read login for a managed Postgres database has `pg_read_all_data`, which includes `pg_authid`, so it can read the SCRAM verifiers of every role in that database.
- **The Content-Security-Policy only reports by default.** Set `CSP_ENFORCE=1` to enforce it.
- **Rate limits need `TRUSTED_PROXIES`.** While it is empty, all visitors share one limit.
- **Deploy keys with write access.** A push made with one can count as a push by a project admin and apply without approval. Use read-only deploy keys.
- **Crates are not backed up**, and they share the host's disk unless you give their volume its own.

Anyone who can push to a connected repository or deploy an app can run code on your server inside the limits above. Only give access to people you trust with that.
