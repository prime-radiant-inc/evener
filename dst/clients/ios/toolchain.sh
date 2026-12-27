#!/usr/bin/env bash
# Installs the Swift toolchain the iPhone client host builds with.
#
# Unpacks the official swift:6.4.4-noble image (Docker library, amd64) into
# $SWIFT_ROOT by digest, without a docker daemon. The blobs come from
# mirror.gcr.io, Google's mirror of Docker Hub: auth.docker.io answers a
# browser challenge to non-interactive clients behind this proxy, and
# public.ecr.aws runs out of anonymous quota on shared addresses. Every blob
# is checked against the digest pinned here, so the mirror is not trusted.
#
# Idempotent: does nothing when the pinned image is already unpacked.
set -euo pipefail

SWIFT_ROOT="${SWIFT_ROOT:-/opt/swift-root}"
REGISTRY="${SWIFT_REGISTRY:-https://mirror.gcr.io}"
REPOSITORY=library/swift
MANIFEST=sha256:3fbe72cab3c132f3e441b6298f8626d11ff13eb363dcb23dea40871f9c5a4407 # 6.4.4-noble, linux/amd64
STAMP="$SWIFT_ROOT/.evener-dst-image"

if [ "$(cat "$STAMP" 2>/dev/null || true)" = "$MANIFEST" ]; then
  "$SWIFT_ROOT/usr/bin/swift" --version 2>&1 | head -1
  exit 0
fi

mkdir -p "$SWIFT_ROOT"
work="$(mktemp -d "$SWIFT_ROOT/.pull.XXXXXX")"
trap 'rm -rf "$work"' EXIT

fetch() { # kind digest file
  curl --fail --silent --show-error --location --retry 5 --retry-all-errors -C - \
    -H 'Accept: application/vnd.oci.image.manifest.v1+json, application/vnd.docker.distribution.manifest.v2+json' \
    "$REGISTRY/v2/$REPOSITORY/$1/$2" -o "$3"
  echo "${2#sha256:}  $3" | sha256sum --check --quiet
}

fetch manifests "$MANIFEST" "$work/manifest.json"
for digest in $(python3 -I -c 'import json,sys
for layer in json.load(open(sys.argv[1]))["layers"]: print(layer["digest"])' "$work/manifest.json"); do
  echo "layer $digest" >&2
  fetch blobs "$digest" "$work/layer"
  # Later layers win. Whiteouts only ever delete apt lists in this image.
  nice -n 10 tar -xzf "$work/layer" -C "$SWIFT_ROOT" \
    --no-same-owner --exclude='.wh.*' --exclude='dev/*' --exclude='proc/*' --exclude='sys/*'
  rm "$work/layer"
done
echo "$MANIFEST" >"$STAMP"
"$SWIFT_ROOT/usr/bin/swift" --version
