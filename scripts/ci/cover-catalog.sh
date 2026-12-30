#!/usr/bin/env bash
# Import one data file from the matching release. Never start the source image.
set -euo pipefail
cd "$(dirname "$0")/../.."
image='hkccr.ccs.tencentyun.com/gdgeek/maya-api@sha256:ee967e755a1c2df1858710f7d7a983e2b0a61f26250bf271fd619281f587664c'
expected='e6fab1b7367ab7026027b34cf6d6631d48ef08d64efb389b288a225a8121ae3b'
dest=apps/api/database/gb-boxart.bin
if [[ -f "$dest" ]]; then
  printf '%s  %s\n' "$expected" "$dest" | shasum -a 256 -c -
  exit 0
fi
stage=$(mktemp -d)
container=''
cleanup() {
  if [[ -n "$container" ]]; then docker rm "$container" >/dev/null; fi
  rm -rf "$stage"
}
trap cleanup EXIT
for attempt in 1 2 3; do
  if docker pull --platform linux/amd64 "$image" >/dev/null 2>&1; then break; fi
  if [[ $attempt == 3 ]]; then echo 'Cannot pull the pinned catalog image.' >&2; exit 1; fi
  sleep 5
done
container=$(docker create --platform linux/amd64 "$image")
docker cp "$container:/app/database/gb-boxart.bin" "$stage/catalog"
printf '%s  %s\n' "$expected" "$stage/catalog" | shasum -a 256 -c -
mv "$stage/catalog" "$dest"
