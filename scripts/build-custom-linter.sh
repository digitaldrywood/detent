#!/usr/bin/env bash
set -euo pipefail

version=${1:?golangci-lint version required}
heft_version=${2:?Heft version required}
output=${3:?output path required}
case "$output" in
	/*) ;;
	*) output="$PWD/$output" ;;
esac

export GOWORK=off
module=github.com/golangci/golangci-lint/v2
go mod download "$module@$version"
module_dir="$(go env GOMODCACHE)/$module@$version"
temp_root=${TMPDIR:-${TMP:-${TEMP:-$PWD/tmp}}}
mkdir -p "$temp_root" "$(dirname "$output")"
source_dir=$(mktemp -d "$temp_root/detent-custom-linter.XXXXXXXX")
trap 'rm -rf -- "$source_dir"' EXIT
cp -R "$module_dir/." "$source_dir"
chmod -R u+w "$source_dir"
cd "$source_dir"
cat > cmd/golangci-lint/plugins.go <<'GO'
package main

import _ "github.com/digitaldrywood/heft/plugin"
GO
go get "github.com/digitaldrywood/heft/plugin@$heft_version"
go build -p "${TEST_PROCS:-4}" -ldflags="-s -w -X main.version=${version}-heft-${heft_version} -X main.date=(module)" -o "$output" ./cmd/golangci-lint
