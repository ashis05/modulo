#!/usr/bin/env bash
# Build and push the release images from this machine, without GitHub Actions.
# Mirrors .github/workflows/release.yml: same images, contexts,
# Dockerfiles, VERSION build arg, linux/amd64, tags <sha> (and :main when HEAD is
# main's tip), each pushed under its modulo-* name. Keep the IMAGES list below in step with that workflow's matrix.
#
# Needs a prior `docker login ghcr.io` with a token that has write:packages.
# This script never reads, prints or stores a token.
#
#   scripts/release-local.sh              build and push
#   DRY_RUN=1 scripts/release-local.sh    print the commands, run nothing
#   REGISTRY_OWNER=someone scripts/...    push to ghcr.io/someone instead
set -euo pipefail

cd "$(git rev-parse --show-toplevel)"

REGISTRY="${REGISTRY:-ghcr.io}"
OWNER="${REGISTRY_OWNER:-ashis05}"
PLATFORM="${PLATFORM:-linux/amd64}"
DRY_RUN="${DRY_RUN:-}"

# image|context|dockerfile
IMAGES=(
  "modulo-panel|panel|panel/Dockerfile"
  "modulo-migrate|.|deploy/migrate.Dockerfile"
  "modulo-agent|.|agent/Dockerfile"
  "modulo-dbq|.|agent/Dockerfile.dbq"
  "modulo-dbgate|.|agent/Dockerfile.dbgate"
)

die() { echo "release-local: $*" >&2; exit 1; }

# Tracked changes and untracked, non-ignored files both make the tree dirty.
# (Untracked key files must be gitignored; they are not touched by this script.)
if [ -n "$(git status --porcelain)" ]; then
  die "working tree is not clean; commit or stash first (the images must match one commit)"
fi

SHA="$(git rev-parse HEAD)"
TAG_MAIN=""
if [ "$(git rev-parse --verify -q refs/heads/main || true)" = "$SHA" ]; then
  TAG_MAIN=1
fi

if [ -z "$DRY_RUN" ]; then
  command -v docker >/dev/null || die "docker not found"
  docker buildx version >/dev/null 2>&1 || die "docker buildx is not available"
  # Only checks that credentials for the registry exist; the value is never read.
  if ! grep -q "\"$REGISTRY\"" "${DOCKER_CONFIG:-$HOME/.docker}/config.json" 2>/dev/null; then
    die "not logged in to $REGISTRY. Run this yourself, with a token that has write:packages:
  echo <token> | docker login $REGISTRY -u $OWNER --password-stdin"
  fi
fi

run() {
  if [ -n "$DRY_RUN" ]; then
    printf '+'; printf ' %q' "$@"; printf '\n'
  else
    "$@"
  fi
}

SOURCE_URL="https://github.com/ashis05/modulo" # links the GHCR package to the repo

echo "release-local: commit $SHA, platform $PLATFORM, registry $REGISTRY/$OWNER${DRY_RUN:+ (dry run)}"

for entry in "${IMAGES[@]}"; do
  IFS='|' read -r image context dockerfile <<<"$entry"
  ref="$REGISTRY/$OWNER/$image"
  tags=(-t "$ref:$SHA")
  [ -n "$TAG_MAIN" ] && tags+=(-t "$ref:main")
  echo "== $image"
  run docker buildx build --platform "$PLATFORM" --push \
    --label "org.opencontainers.image.source=$SOURCE_URL" \
    --label "org.opencontainers.image.licenses=MIT" \
    --provenance=false --sbom=false \
    --annotation "manifest:org.opencontainers.image.source=$SOURCE_URL" \
    -f "$dockerfile" --build-arg "VERSION=$SHA" "${tags[@]}" "$context" \
    || die "build or push of $image failed (if it was a denied push, check the token has write:packages)"
done

echo
echo "Digests (pin these, for example DBQ_IMAGE=<ref>@<digest>):"
for entry in "${IMAGES[@]}"; do
  IFS='|' read -r image _ _ <<<"$entry"
  ref="$REGISTRY/$OWNER/$image"
  if [ -n "$DRY_RUN" ]; then
    run docker buildx imagetools inspect "$ref:$SHA" --format '{{.Manifest.Digest}}'
  else
    digest="$(docker buildx imagetools inspect "$ref:$SHA" --format '{{.Manifest.Digest}}')" \
      || die "could not read the digest of $ref:$SHA"
    echo "$ref@$digest"
  fi
done
