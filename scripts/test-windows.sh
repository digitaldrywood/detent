#!/usr/bin/env bash
set -euo pipefail

if [ "$#" -lt 1 ]; then
    printf 'Usage: %s <go-package> [go-test-binary-flags...]\n' "$0" >&2
    printf 'Example: %s ./internal/shell -test.v\n' "$0" >&2
    exit 1
fi

pkg="$1"
shift

image="${DETENT_WINE_IMAGE:-detent-wine:trixie}"
mkdir -p "$PWD/tmp"
tmp_dir="$(mktemp -d "$PWD/tmp/detent-win-test.XXXXXX")"
trap 'rm -rf "$tmp_dir"' EXIT

GOTOOLCHAIN="$(awk '$1 == "toolchain" {print $2}' go.mod 2>/dev/null || true)"
export GOTOOLCHAIN="${GOTOOLCHAIN:-auto}"

CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go test -c -o "$tmp_dir/pkg.test.exe" "$pkg"

if command -v wine64 >/dev/null 2>&1; then
    WINEDEBUG=-all WINEARCH=win64 wine64 "$tmp_dir/pkg.test.exe" "$@"
    exit 0
fi

if [ "$(uname -m)" != "x86_64" ] && [ "$(uname -m)" != "amd64" ]; then
    printf 'Wine 10 requires native x86_64 Linux (Rosetta GDT is unsupported on Apple Silicon). Run on an x86_64 Linux host or via GitHub Actions .github/workflows/windows-test.yml.\n' >&2
    exit 1
fi

if ! command -v docker >/dev/null 2>&1; then
    printf 'Neither wine64 nor docker is available to run %s.\n' "$pkg" >&2
    exit 1
fi

if ! docker image inspect "$image" >/dev/null 2>&1; then
    docker build --platform linux/amd64 -t "$image" - <<'DOCKERFILE'
FROM debian:trixie-slim
RUN apt-get update \
 && apt-get install -y --no-install-recommends wine64 ca-certificates \
 && rm -rf /var/lib/apt/lists/*
DOCKERFILE
fi

docker run --rm --platform linux/amd64 \
    -e WINEDEBUG=-all \
    -e WINEARCH=win64 \
    -e WINEPREFIX=/tmp/wineprefix \
    -v "$tmp_dir:/work" \
    -w /work \
    "$image" \
    sh -c 'if command -v wine64 >/dev/null 2>&1; then exec wine64 "$@"; else exec /usr/lib/wine/wine64 "$@"; fi' -- /work/pkg.test.exe "$@"
