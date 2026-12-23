#!/usr/bin/env bash
# One-time setup on the server: Garage secret files. Idempotent. Run:
#   sudo bash setup-garage-secrets.sh
# Never prints secret values. Existing secrets are kept (delete a file first to rotate it).
# Garage refuses to start if a secret file is world-readable, so the files are 0400,
# owned by uid 10003 (Garage), in a directory only that uid can enter.
set -euo pipefail
umask 077

[ "$(id -u)" -eq 0 ] || { echo "run with sudo" >&2; exit 1; }

S=/opt/modulo/secrets
G=$S/garage
AGENT_DIR=$S/agent
GARAGE_UID=10003
AGENT_UID=10002
done_=()

[ -d "$AGENT_DIR" ] || { echo "missing $AGENT_DIR (run setup-agent-secrets.sh first)" >&2; exit 1; }

# 1. garage secrets dir
install -d -m 700 -o $GARAGE_UID -g $GARAGE_UID "$G"
done_+=("$G (700, uid $GARAGE_UID)")

# 2. rpc secret (random 32 bytes as 64 hex), never echoed
if [ -s "$G/rpc-secret" ]; then
  done_+=("rpc-secret already existed, kept")
else
  openssl rand -hex 32 | tr -d '\n' > "$G/rpc-secret"
  done_+=("rpc-secret generated")
fi

# 3. admin token
if [ -s "$G/admin-token" ]; then
  done_+=("admin-token already existed, kept")
else
  openssl rand -hex 32 | tr -d '\n' > "$G/admin-token"
  done_+=("admin-token generated")
fi

# 3b. metrics token: separate from the admin token, so a scraper that can read /metrics
# cannot call the admin API
if [ -s "$G/metrics-token" ]; then
  done_+=("metrics-token already existed, kept")
else
  openssl rand -hex 32 | tr -d '\n' > "$G/metrics-token"
  done_+=("metrics-token generated")
fi

# Owner and mode on every run, so a file made by hand or by an older run is repaired.
chown $GARAGE_UID:$GARAGE_UID "$G/rpc-secret" "$G/admin-token" "$G/metrics-token"
chmod 400 "$G/rpc-secret" "$G/admin-token" "$G/metrics-token"

# 4. the agent's copy of the admin token (re-copied every run, so a rotation propagates)
install -m 400 -o $AGENT_UID -g $AGENT_UID "$G/admin-token" "$AGENT_DIR/garage-admin-token"
done_+=("agent copy: garage-admin-token (400, uid $AGENT_UID)")

echo "setup-garage-secrets: done"
printf '  - %s\n' "${done_[@]}"
echo "next: docker compose pull && docker compose up -d   (in the folder with compose.yml)"
