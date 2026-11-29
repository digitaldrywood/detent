#!/usr/bin/env bash
set -euo pipefail

version="$1"
heft_version="$2"
output_path="$3"
procs="$4"
module="github.com/golangci/golangci-lint/v2"
temp_root="${TMPDIR:-${TMP:-${TEMP:-$PWD/tmp}}}"
export GOWORK=off

go mod download "$module@$version"
module_path="$(go env GOMODCACHE)/$module@$version"
mkdir -p "$temp_root" "$(dirname "$output_path")"
source_dir="$(mktemp -d "$temp_root/detent-golangci-lint.XXXXXX")"
trap 'rm -rf "$source_dir"' EXIT

cp -R "$module_path/." "$source_dir"
chmod -R u+w "$source_dir"
cat > "$source_dir/cmd/golangci-lint/plugins.go" <<'GO'
package main

import _ "github.com/digitaldrywood/heft/plugin"
GO

cd "$source_dir"
go mod edit -require="github.com/digitaldrywood/heft@$heft_version"
build_date="$(date -u +%Y-%m-%dT%H:%M:%SZ)"
go build -mod=mod -buildvcs=false -p "$procs" \
	-ldflags "-s -w -X main.version=$version-custom -X main.date=$build_date" \
	-o "$output_path" ./cmd/golangci-lint
