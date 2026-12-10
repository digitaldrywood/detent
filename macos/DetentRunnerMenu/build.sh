#!/usr/bin/env bash
set -euo pipefail

script_dir="$(cd "$(dirname "$0")" && pwd -P)"
repo_root="$(cd "$script_dir/../.." && pwd -P)"
output_dir="${1:-$repo_root/tmp/macos}"
app_name="Detent Runner.app"
app_bundle="$output_dir/$app_name"
sign_identity="${DETENT_CODESIGN_IDENTITY:--}"
version="${DETENT_VERSION:-$(git -C "$repo_root" describe --tags --always 2>/dev/null || echo 1.0.0)}"
short_version="${version#v}"

if [[ "$(uname -s)" != "Darwin" ]]; then
	printf '%s\n' "Detent Runner menu bar app can only be built on macOS." >&2
	exit 1
fi

command -v swift >/dev/null 2>&1 || {
	printf '%s\n' "swift is required to build Detent Runner.app" >&2
	exit 1
}

(
	cd "$script_dir"
	swift build -c release --product DetentRunnerMenu
)

bin_dir="$(cd "$script_dir" && swift build -c release --show-bin-path)"
binary="$bin_dir/DetentRunnerMenu"
[[ -x "$binary" ]] || {
	printf 'Built binary not found at %s\n' "$binary" >&2
	exit 1
}

rm -rf "$app_bundle"
mkdir -p "$app_bundle/Contents/MacOS" "$app_bundle/Contents/Resources"
install -m 0755 "$binary" "$app_bundle/Contents/MacOS/DetentRunnerMenu"
cp "$script_dir/Info.plist" "$app_bundle/Contents/Info.plist"

if [[ -n "$short_version" ]] && command -v /usr/libexec/PlistBuddy >/dev/null 2>&1; then
	/usr/libexec/PlistBuddy -c "Set :CFBundleShortVersionString $short_version" "$app_bundle/Contents/Info.plist" >/dev/null 2>&1 || true
fi

if [[ "$sign_identity" == "-" ]]; then
	codesign --force --deep --sign - "$app_bundle"
else
	codesign --force --deep --options runtime --timestamp --sign "$sign_identity" "$app_bundle"
fi

codesign --verify --deep --strict "$app_bundle"
printf 'Built and signed %s\n' "$app_bundle"
