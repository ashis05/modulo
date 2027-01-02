#!/usr/bin/env bash
# One-time setup on the server: registry password and htpasswd, and the agent's
# copies of the secrets. Idempotent. Run:
#   sudo bash setup-agent-secrets.sh
# First create /opt/modulo/secrets/{app-id,private-key.pem,db-password} and the
# panel/ folder (see README.md).
# Never prints secret values. Existing registry-password and htpasswd are kept
# (delete them first if you want to rotate).
set -euo pipefail
umask 077

[ "$(id -u)" -eq 0 ] || { echo "run with sudo" >&2; exit 1; }

S=/opt/modulo/secrets
AGENT_DIR=$S/agent
AUTH_DIR=/opt/modulo/registry-auth
AGENT_UID=10002
HTTPD_IMAGE=httpd:2.4.71-alpine3.24
done_=() ; todo=()

for f in app-id private-key.pem db-password; do
  [ -f "$S/$f" ] || { echo "missing $S/$f" >&2; exit 1; }
done

# 1. agent secrets dir
install -d -m 700 -o $AGENT_UID -g $AGENT_UID "$AGENT_DIR"
done_+=("$AGENT_DIR (700, uid $AGENT_UID)")

# 2. registry password (random, never echoed)
if [ -s $S/registry-password ]; then
  done_+=("registry-password already existed, kept")
else
  openssl rand -hex 32 | tr -d '\n' > $S/registry-password
  chmod 400 $S/registry-password
  done_+=("registry-password generated")
fi

# 3. htpasswd (bcrypt, password via stdin)
install -d -m 755 $AUTH_DIR
if [ -s $AUTH_DIR/htpasswd ]; then
  done_+=("htpasswd already existed, kept")
else
  docker run --rm -i --entrypoint htpasswd "$HTTPD_IMAGE" -iBn modulo \
    < $S/registry-password > $AUTH_DIR/htpasswd
  [ -s $AUTH_DIR/htpasswd ] || { rm -f $AUTH_DIR/htpasswd; echo "htpasswd failed" >&2; exit 1; }
  done_+=("htpasswd generated for user modulo")
fi
chmod 444 $AUTH_DIR/htpasswd # a bcrypt hash, not the password

# 4. agent's copies (re-copied every run, so rotations propagate)
install -m 400 -o $AGENT_UID -g $AGENT_UID $S/app-id          $AGENT_DIR/github-app-id
install -m 400 -o $AGENT_UID -g $AGENT_UID $S/private-key.pem $AGENT_DIR/github-app-private-key.pem
# the panel's copy is the one known to work against the database
DBPW=$S/panel/db-password; [ -f "$DBPW" ] || DBPW=$S/db-password
install -m 400 -o $AGENT_UID -g $AGENT_UID $DBPW $AGENT_DIR/db-password
install -m 400 -o $AGENT_UID -g $AGENT_UID $S/registry-password $AGENT_DIR/registry-password
done_+=("agent copies: github-app-id, github-app-private-key.pem, db-password, registry-password (400)")

# 5. panel webhook secret, only if not already there
if [ -f $S/panel/github-webhook-secret ]; then
  done_+=("panel/github-webhook-secret already present")
elif [ -f $S/webhook-secret ]; then
  install -m 400 -o 10001 -g 10001 $S/webhook-secret $S/panel/github-webhook-secret
  done_+=("panel/github-webhook-secret copied")
fi

# 6. rootless BuildKit needs unprivileged user namespaces
userns=$(cat /proc/sys/kernel/unprivileged_userns_clone 2>/dev/null || echo n/a)
maxns=$(cat /proc/sys/user/max_user_namespaces 2>/dev/null || echo 0)
aa=$(cat /proc/sys/kernel/apparmor_restrict_unprivileged_userns 2>/dev/null || echo n/a)
userns_msg="unprivileged_userns_clone=$userns max_user_namespaces=$maxns apparmor_restrict_unprivileged_userns=$aa"
if { [ "$userns" = 1 ] || [ "$userns" = n/a ]; } && [ "$maxns" -gt 0 ] && [ "$aa" != 1 ]; then
  userns_msg="$userns_msg -> OK"
else
  keys=() # only what this kernel has: sysctl fails on an unknown key
  [ "$userns" = n/a ] || keys+=(kernel.unprivileged_userns_clone=1)
  [ ! -e /proc/sys/user/max_user_namespaces ] || keys+=(user.max_user_namespaces=28633)
  [ "$aa" = n/a ] || keys+=(kernel.apparmor_restrict_unprivileged_userns=0)
  if [ ${#keys[@]} -gt 0 ]; then
    userns_msg="$userns_msg -> NOT OK. Not changed. If needed, run (persist in /etc/sysctl.d/):
    sysctl -w ${keys[*]}"
  else
    userns_msg="$userns_msg -> NOT OK. This kernel has no setting to enable them."
  fi
fi

echo "== setup-agent-secrets summary =="
printf ' - %s\n' "${done_[@]}"
echo "User namespaces: $userns_msg"
echo "Docker group id: $(getent group docker | cut -d: -f3) (set this as DOCKER_GID in .env)"
ls -ln $AGENT_DIR
echo "Next: run setup-garage-secrets.sh, then continue with the install steps in README.md."
