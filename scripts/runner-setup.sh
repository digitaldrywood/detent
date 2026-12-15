#!/usr/bin/env bash
set -euo pipefail

matches_go_tool() {
	local binary="$1" package="$2" version="$3" toolchain="$4"
	[[ -x "$binary" ]] || return 1
	go version -m "$binary" 2>/dev/null | awk -v package="$package" -v version="$version" -v toolchain="$toolchain" '
		NR == 1 { compiler = $NF }
		$1 == "path" { path = $2 }
		$1 == "mod" { module_version = $3 }
		$1 == "=>" { replaced = 1 }
		END { exit !(path == package && module_version == version && !replaced && (toolchain == "" || compiler == toolchain)) }
	'
}

matches_custom_gcl() {
	local binary="$1" version="$2" heft_version="$3" toolchain="$4"
	[[ -x "$binary" ]] || return 1
	go version -m "$binary" 2>/dev/null | awk -v version="$version" -v heft_version="$heft_version" -v toolchain="$toolchain" '
		NR == 1 { compiler = $NF }
		$1 == "dep" && $2 == "github.com/golangci/golangci-lint/v2" { lint_version = $3 }
		$1 == "dep" && $2 == "github.com/digitaldrywood/heft" { plugin_version = $3 }
		$1 == "=>" { replaced = 1 }
		END { exit !(lint_version == version && plugin_version == heft_version && !replaced && (toolchain == "" || toolchain == "auto" || compiler == toolchain)) }
	'
}

install_binary_atomic() {
	local src="$1" dst="$2"
	mkdir -p "$(dirname "$dst")"
	local staged
	staged=$(mktemp "$dst.XXXXXX")
	if ! install -m 0755 "$src" "$staged"; then
		rm -f "$staged"
		return 1
	fi
	if ! mv -f "$staged" "$dst"; then
		rm -f "$staged"
		return 1
	fi
}

case "${1:-}" in
	go-tool)
		package="$2"
		version="$3"
		binary="$4"
		toolchain="${5:-}"
		if [[ "$binary" != */* ]]; then
			install_dir="$(go env GOBIN)"
			install_dir="${install_dir:-$(go env GOPATH)/bin}"
			binary="$install_dir/$binary"
		fi
		if matches_go_tool "$binary" "$package" "$version" "$toolchain"; then
			exit 0
		fi
		mkdir -p "$(dirname "$binary")"
		available="$(command -v "${binary##*/}" || true)"
		if [[ "$available" != "$binary" ]] && matches_go_tool "$available" "$package" "$version" "$toolchain"; then
			install_binary_atomic "$available" "$binary"
		else
			printf 'Installing %s@%s\n' "$package" "$version"
			temp_root="${TMPDIR:-${TMP:-${TEMP:-$PWD/tmp}}}"
			mkdir -p "$temp_root"
			install_dir=$(mktemp -d "$temp_root/detent-gotool.XXXXXXXX")
			trap 'rm -rf "$install_dir"' EXIT
			GOTOOLCHAIN="${toolchain:-${GOTOOLCHAIN:-auto}}" GOBIN="$install_dir" go install -p "${TEST_PROCS:-4}" "$package@$version"
			install_binary_atomic "$install_dir/${binary##*/}" "$binary"
		fi
		;;
	golangci-lint-custom)
		version="${2:?golangci-lint version required}"
		heft_version="${3:?heft version required}"
		binary="${4:?destination required}"
		toolchain="${5:-${GOTOOLCHAIN:-}}"
		digest="${6:-}"
		if [[ -z "$digest" ]]; then
			digest="$( (cat .custom-gcl.yml go.mod go.sum 2>/dev/null) | (shasum -a 256 2>/dev/null || sha256sum) | awk '{ print substr($1, 1, 16) }' )"
		fi
		if matches_custom_gcl "$binary" "$version" "$heft_version" "$toolchain"; then
			exit 0
		fi
		shared_cache_root="${XDG_CACHE_HOME:-${HOME:+$HOME/.cache}}"
		shared_binary=""
		if [[ -n "$shared_cache_root" && -n "$digest" ]]; then
			shared_binary="$shared_cache_root/detent-tools/golangci-lint-custom/${version}-heft-${heft_version}/${toolchain:-auto}/${digest}/golangci-lint-custom"
		fi
		if [[ -n "$shared_binary" && "$shared_binary" != "$binary" ]] && matches_custom_gcl "$shared_binary" "$version" "$heft_version" "$toolchain"; then
			install_binary_atomic "$shared_binary" "$binary"
			exit 0
		fi
		available="$(command -v golangci-lint-custom || true)"
		if [[ -n "$available" && "$available" != "$binary" ]] && matches_custom_gcl "$available" "$version" "$heft_version" "$toolchain"; then
			install_binary_atomic "$available" "$binary"
			exit 0
		fi
		lint_module=github.com/golangci/golangci-lint/v2
		heft_module=github.com/digitaldrywood/heft
		temp_root="${TMPDIR:-${TMP:-${TEMP:-$PWD/tmp}}}"
		mkdir -p "$temp_root" "$(dirname "$binary")"
		build_dir=$(mktemp -d "$temp_root/detent-gcl.XXXXXXXX")
		trap 'rm -rf "$build_dir"' EXIT
		printf 'Building golangci-lint %s with Heft %s from Go modules\n' "$version" "$heft_version"
		export GOWORK=off
		(
			cd "$build_dir"
			go mod init example.invalid/detent/golangci-lint-custom
			go mod edit "-require=$lint_module@$version" "-require=$heft_module@$heft_version"
			go mod download "$lint_module"
			module_dir=$(go list -mod=mod -m -f '{{.Dir}}' "$lint_module")
			cp "$module_dir"/cmd/golangci-lint/*.go .
			printf 'package main\n\nimport _ "%s/plugin"\n' "$heft_module" > heft_plugin.go
			go build -p "${TEST_PROCS:-4}" -mod=mod -trimpath -buildvcs=false \
				-ldflags "-s -w -X main.version=$version-custom-gcl -X main.date=$(date -u +%Y-%m-%dT%H:%M:%SZ)" \
				-o golangci-lint-custom .
		)
		install_binary_atomic "$build_dir/golangci-lint-custom" "$binary"
		if [[ -n "$shared_binary" && "$shared_binary" != "$binary" ]]; then
			install_binary_atomic "$build_dir/golangci-lint-custom" "$shared_binary" 2>/dev/null || true
		fi
		;;
	node-deps)
		cd "$2"
		[[ -f package.json ]] || exit 0
		digest="$(node -e '
			const fs = require("node:fs");
			const hash = require("node:crypto").createHash("sha256");
			for (const file of ["package.json", "package-lock.json"]) hash.update(fs.readFileSync(file));
			hash.update([process.version, process.platform, process.arch].join("\0"));
			process.stdout.write(hash.digest("hex"));
		')"
		stamp=node_modules/.detent-runner-setup
		if [[ -f "$stamp" && "$(cat "$stamp")" == "$digest" ]]; then
			exit 0
		fi
		npm ci --include=dev --no-audit --no-fund
		printf '%s\n' "$digest" > "$stamp"
		;;
	"")
		exec make setup GOLANGCI_LINT_DIR="$(go env GOPATH)/bin" GOBIN="$(go env GOPATH)/bin"
		;;
	*)
		printf 'Unknown setup action: %s\n' "$1" >&2
		exit 1
		;;
esac
