#!/usr/bin/env bash
# Build standalone archives from the same allowlist of data as the image.
set -euo pipefail
cd "$(dirname "$0")/../.."
root=$PWD
mkdir -p artifacts
stage=$(mktemp -d "$root/artifacts/.package.XXXXXXXX")
trap 'rm -rf "$stage"' EXIT
export COPYFILE_DISABLE=1
for target in linux-amd64 darwin-arm64; do
  name="maya-api-$target"
  dir="$stage/$name"
  mkdir -p "$dir/database"
  (
    cd apps/api-go
    CGO_ENABLED=0 GOOS="${target%-*}" GOARCH="${target#*-}" \
      go build -mod=readonly -tags nodynamic -trimpath -buildvcs=false -ldflags="-s -w" -o "$dir/maya-api" .
  )
  cp apps/api/database/*.sql apps/api/database/gb-nintendo-life.json apps/api/database/gb-default.mono apps/api/database/gb-default.webp apps/api/database/gb-gallery.json.gz "$dir/database/"
  if [[ -f apps/api/database/gb-boxart.bin ]]; then
    cp apps/api/database/gb-boxart.bin "$dir/database/"
  fi
  cp apps/api-go/README.md "$dir/"
  tar -C "$stage" -czf "$stage/$name.tar.gz" "$name"
  mv "$stage/$name.tar.gz" artifacts/
done
cd artifacts
shasum -a 256 maya-api-linux-amd64.tar.gz maya-api-darwin-arm64.tar.gz > maya-api.sha256
cat maya-api.sha256
