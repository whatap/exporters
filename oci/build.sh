#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")"

version=$(awk -F= '$1 == "version" {print $2}' build.txt)
date=$(awk -F= '$1 == "release_date" {print $2}' build.txt)
if [[ ! $version =~ ^[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?$ || ! $date =~ ^[0-9]{4}-[0-9]{2}-[0-9]{2}$ ]]; then
    printf '%s\n' 'Invalid version or release_date in build.txt' >&2
    exit 1
fi

out=${OUT_DIR:-bin}
for arch in amd64 arm64; do
    mkdir -p "$out/$arch"
    dest="$out/$arch/oci_metrics_exporter"
    CGO_ENABLED=0 GOOS=linux GOARCH="$arch" go build -trimpath -mod=readonly \
        -ldflags "-X main.version=$version -X main.releaseDate=$date" -o "$dest" .
    printf 'Built %s (%s, %s)\n' "$dest" "$version" "$date"
done
