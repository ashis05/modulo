#!/usr/bin/env bash
# system-install-bundle.sh: back up the files of Modulo that the agent cannot read.
#
# Run by the operator on the server, with sudo (the secrets are root-only):
#   sudo ./scripts/system-install-bundle.sh --recipient age1... --bucket <bucket> \
#        --endpoint https://<account-id>.r2.cloudflarestorage.com [--prefix modulo/]
#   sudo ./scripts/system-install-bundle.sh --dry-run     # list the paths, send nothing
#
# What it does: tar | gzip | age -r <keys recipient> | aws s3 cp - s3://<bucket>/<key>
# The plaintext only ever exists inside pipes. No temp file, no staging directory.
#
# Why `aws s3 cp -` and not rclone: the AWS CLI reads its credentials from the
# environment (AWS_ACCESS_KEY_ID, AWS_SECRET_ACCESS_KEY) and needs no config file at
# all, and it streams stdin. rclone would need either a config file holding the
# secret or a pile of RCLONE_S3_* variables. The two R2 credentials are asked for
# with `read -s` (no echo), live only in this shell's variables, are handed to the
# one aws process through its environment (never argv, so not in `ps`), and are never
# written to disk or printed.
#
# The object is <prefix>system/install/<UTC timestamp>.tar.gz.age in the bucket
# named by --bucket. Use the same --recipient as the "keys" age key of the
# system backup, so the two private keys (db, keys) are all RECOVERY.md needs.
#
# Run it again after ANY change to /opt/stacks/modulo/.env, compose.yml, the Traefik
# static config, buildkitd.toml, garage/garage.toml, the cloudflared stack, or anything
# under /opt/modulo/secrets
# (docs/RECOVERY.md says the same).
set -euo pipefail
umask 077

# What goes into the bundle. These are the default paths; override them with
# environment variables if your server differs.
MODULO_STACK="${MODULO_STACK:-/opt/stacks/modulo}"
# The folder of the cloudflared stack. Keep its tunnel token in a mode-600 .env
# inside that folder, so copying the folder covers it.
CLOUDFLARED_STACK="${CLOUDFLARED_STACK:-/opt/stacks/cloudflared}"
SECRETS_DIR="${SECRETS_DIR:-/opt/modulo/secrets}"
REGISTRY_AUTH_DIR="${REGISTRY_AUTH_DIR:-/opt/modulo/registry-auth}"

BUCKET=""
PREFIX=""
ENDPOINT=""
RECIPIENT=""
RECIPIENT_FILE=""
DRY_RUN=0

usage() {
  cat >&2 <<USAGE
usage: sudo $0 [--dry-run] (--recipient age1... | --recipient-file FILE)
               --endpoint https://<account-id>.r2.cloudflarestorage.com
               --bucket <bucket> [--prefix modulo/]

  --recipient       the PUBLIC age key of the "keys" key (modulo-system-keys.key)
  --recipient-file  a file holding that public key (one line, age1...)
  --endpoint        the R2 S3 endpoint
  --bucket          the bucket to upload to (required)
  --prefix          optional key prefix, the same one set in the panel (ends with /)
  --dry-run         list what would be included (paths only) and exit
The R2 access key id and secret are asked for on the terminal.
USAGE
  exit 2
}

die() { echo "error: $*" >&2; exit 1; }

while [ $# -gt 0 ]; do
  case "$1" in
    --recipient) [ $# -ge 2 ] || usage; RECIPIENT="$2"; shift 2 ;;
    --recipient-file) [ $# -ge 2 ] || usage; RECIPIENT_FILE="$2"; shift 2 ;;
    --endpoint) [ $# -ge 2 ] || usage; ENDPOINT="$2"; shift 2 ;;
    --bucket) [ $# -ge 2 ] || usage; BUCKET="$2"; shift 2 ;;
    --prefix) [ $# -ge 2 ] || usage; PREFIX="$2"; shift 2 ;;
    --dry-run) DRY_RUN=1; shift ;;
    -h|--help) usage ;;
    *) echo "unknown argument: $1" >&2; usage ;;
  esac
done

# Paths in the bundle, relative to / (so a restore is `tar -xzf - -C /`).
# Only these are read; nothing else on the host is touched.
PATHS=(
  "${MODULO_STACK}/.env"
  "${MODULO_STACK}/compose.yml"
  "${MODULO_STACK}/buildkitd.toml"
  "${MODULO_STACK}/traefik"
  "${MODULO_STACK}/garage"
  "${CLOUDFLARED_STACK}"
  "${SECRETS_DIR}"
  "${REGISTRY_AUTH_DIR}"
)

[ -n "$BUCKET" ] || die "give --bucket (the bucket to upload the bundle to)"

# --- dry run: paths only, never contents ---
if [ "$DRY_RUN" -eq 1 ]; then
  echo "Would include (paths only, nothing is read or sent):"
  for p in "${PATHS[@]}"; do
    if [ -e "$p" ]; then echo "  present  $p"; else echo "  MISSING  $p"; fi
  done
  echo "Would write: s3://${BUCKET}/${PREFIX}system/install/<UTC timestamp>.tar.gz.age"
  exit 0
fi

# --- prerequisites ---
[ "$(id -u)" -eq 0 ] || die "run with sudo (the secrets are root-only)"
for c in tar gzip age aws date; do
  command -v "$c" >/dev/null 2>&1 || die "'$c' is not installed (Debian: apt install age awscli; or the AWS CLI v2 installer)"
done
if [ -n "$RECIPIENT_FILE" ]; then
  [ -r "$RECIPIENT_FILE" ] || die "cannot read --recipient-file $RECIPIENT_FILE"
  RECIPIENT="$(head -n1 "$RECIPIENT_FILE" | tr -d '[:space:]')"
fi
[ -n "$RECIPIENT" ] || die "give --recipient or --recipient-file (the public key of the keys age key)"
case "$RECIPIENT" in
  age1*) ;;
  AGE-SECRET-KEY-*) die "that is a PRIVATE age key. Never put it on the server. Pass the public key (age1...)" ;;
  *) die "recipient must start with age1" ;;
esac
[ -n "$ENDPOINT" ] || die "give --endpoint (https://<account-id>.r2.cloudflarestorage.com)"
case "$ENDPOINT" in https://*) ;; *) die "--endpoint must be https://" ;; esac
case "$PREFIX" in ""|*/) ;; *) die "--prefix must end with /" ;; esac
for p in "${PATHS[@]}"; do
  [ -e "$p" ] || die "missing $p (set MODULO_STACK, CLOUDFLARED_STACK, SECRETS_DIR or REGISTRY_AUTH_DIR if the server differs)"
done

# --- R2 credentials: prompted, no echo, never in argv or on disk ---
[ -r /dev/tty ] || die "needs a terminal to ask for the R2 credentials"
printf 'R2 access key id: ' >/dev/tty
IFS= read -r -s R2_KEY_ID </dev/tty; printf '\n' >/dev/tty
printf 'R2 secret access key: ' >/dev/tty
IFS= read -r -s R2_SECRET </dev/tty; printf '\n' >/dev/tty
[ -n "$R2_KEY_ID" ] && [ -n "$R2_SECRET" ] || die "both R2 credentials are required"

STAMP="$(date -u +%Y%m%dT%H%M%SZ)"
KEY="${PREFIX}system/install/${STAMP}.tar.gz.age"

# tar names are relative to / (leading slash stripped), so the restore is `-C /`.
REL=()
for p in "${PATHS[@]}"; do REL+=("${p#/}"); done

echo "Encrypting and uploading to s3://${BUCKET}/${KEY} ..."
# R2 does not accept the newer default checksum headers of the AWS CLI; ask for
# them only when required. The credentials are set for this one process only.
tar --numeric-owner -C / -cf - "${REL[@]}" \
  | gzip -9 \
  | age -r "$RECIPIENT" \
  | AWS_ACCESS_KEY_ID="$R2_KEY_ID" AWS_SECRET_ACCESS_KEY="$R2_SECRET" \
    AWS_DEFAULT_REGION=auto \
    AWS_REQUEST_CHECKSUM_CALCULATION=when_required \
    AWS_RESPONSE_CHECKSUM_VALIDATION=when_required \
    aws s3 cp - "s3://${BUCKET}/${KEY}" --endpoint-url "$ENDPOINT" --only-show-errors

# Prove it landed (size only).
SIZE="$(AWS_ACCESS_KEY_ID="$R2_KEY_ID" AWS_SECRET_ACCESS_KEY="$R2_SECRET" AWS_DEFAULT_REGION=auto \
  AWS_REQUEST_CHECKSUM_CALCULATION=when_required AWS_RESPONSE_CHECKSUM_VALIDATION=when_required \
  aws s3api head-object --bucket "$BUCKET" --key "$KEY" --endpoint-url "$ENDPOINT" \
  --query ContentLength --output text)"
unset R2_KEY_ID R2_SECRET
echo "Done: ${KEY} (${SIZE} bytes, age-encrypted)."
echo "Check it decrypts with the keys private key on your laptop, not on the server."
