#!/usr/bin/env bash
set -euo pipefail

script_dir="$(cd "$(dirname "$0")" && pwd -P)"
app_dir="${DETENT_MACOS_APP_DIR:-$HOME/Applications}"
app_bundle="$app_dir/Detent Runner.app"
label="com.digitaldrywood.detent.runner-menu"
launch_agents_dir="${DETENT_LAUNCH_AGENTS_DIR:-$HOME/Library/LaunchAgents}"
plist_path="$launch_agents_dir/$label.plist"
config_path=""
identity_file=""
app_source=""
action="install"

usage() {
	cat <<'EOF'
Usage: install.sh [--install | --enable | --disable | --uninstall] [--app-source PATH] [--config PATH] [--identity-file PATH]

Installs, enables, disables, or removes the Detent Runner macOS menu bar app
for the current user on this Mac.
EOF
}

while [[ $# -gt 0 ]]; do
	case "$1" in
		--install) action="install"; shift ;;
		--enable) action="enable"; shift ;;
		--disable) action="disable"; shift ;;
		--uninstall) action="uninstall"; shift ;;
		--app-source) app_source="${2:?--app-source requires a path}"; shift 2 ;;
		--config) config_path="${2:?--config requires a path}"; shift 2 ;;
		--identity-file) identity_file="${2:?--identity-file requires a path}"; shift 2 ;;
		-h|--help) usage; exit 0 ;;
		*) printf 'Unknown argument: %s\n' "$1" >&2; usage >&2; exit 1 ;;
	esac
done

if [[ "$(uname -s)" != "Darwin" ]]; then
	printf '%s\n' "Detent Runner menu bar app is only supported on macOS." >&2
	exit 1
fi

xml_escape() {
	printf '%s' "$1" | sed -e 's/&/\&amp;/g' -e 's/</\&lt;/g' -e 's/>/\&gt;/g'
}

write_plist() {
	mkdir -p "$launch_agents_dir"
	local exec_path="$app_bundle/Contents/MacOS/DetentRunnerMenu"
	{
		printf '<?xml version="1.0" encoding="UTF-8"?>\n'
		printf '<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">\n'
		printf '<plist version="1.0">\n'
		printf '<dict>\n'
		printf '  <key>Label</key>\n'
		printf '  <string>%s</string>\n' "$label"
		printf '  <key>ProgramArguments</key>\n'
		printf '  <array>\n'
		printf '    <string>%s</string>\n' "$(xml_escape "$exec_path")"
		if [[ -n "$config_path" ]]; then
			printf '    <string>--config</string>\n'
			printf '    <string>%s</string>\n' "$(xml_escape "$config_path")"
		fi
		if [[ -n "$identity_file" ]]; then
			printf '    <string>--identity-file</string>\n'
			printf '    <string>%s</string>\n' "$(xml_escape "$identity_file")"
		fi
		printf '  </array>\n'
		printf '  <key>RunAtLoad</key>\n'
		printf '  <true/>\n'
		printf '  <key>KeepAlive</key>\n'
		printf '  <false/>\n'
		printf '  <key>LimitLoadToSessionType</key>\n'
		printf '  <string>Aqua</string>\n'
		printf '</dict>\n'
		printf '</plist>\n'
	} > "$plist_path"
}

domain="gui/$(id -u)"
target="$domain/$label"

case "$action" in
	install)
		if [[ -z "$app_source" ]]; then
			tmp_build="$(mktemp -d "${TMPDIR:-/tmp}/detent-menu-build.XXXXXX")"
			trap 'rm -rf "$tmp_build"' EXIT
			"$script_dir/build.sh" "$tmp_build"
			app_source="$tmp_build/Detent Runner.app"
		fi
		[[ -d "$app_source" ]] || {
			printf 'Menu bar app bundle not found at %s\n' "$app_source" >&2
			exit 1
		}
		mkdir -p "$app_dir"
		rm -rf "$app_bundle"
		cp -R "$app_source" "$app_bundle"
		write_plist
		if [[ "${DETENT_INSTALL_SKIP_LAUNCHCTL:-0}" != "1" ]] && command -v launchctl >/dev/null 2>&1; then
			launchctl bootout "$target" >/dev/null 2>&1 || true
			launchctl enable "$target" >/dev/null 2>&1 || true
			launchctl bootstrap "$domain" "$plist_path" >/dev/null 2>&1 || true
		fi
		printf 'Installed Detent Runner menu bar app at %s\n' "$app_bundle"
		printf 'Toggle off on this Mac: %s --disable\n' "$script_dir/install.sh"
		;;
	enable)
		[[ -d "$app_bundle" ]] || {
			printf 'Detent Runner.app is not installed at %s; run with --install first.\n' "$app_bundle" >&2
			exit 1
		}
		[[ -f "$plist_path" ]] || write_plist
		if [[ "${DETENT_INSTALL_SKIP_LAUNCHCTL:-0}" != "1" ]] && command -v launchctl >/dev/null 2>&1; then
			launchctl enable "$target" >/dev/null 2>&1 || true
			launchctl bootstrap "$domain" "$plist_path" >/dev/null 2>&1 || launchctl kickstart "$target" >/dev/null 2>&1 || true
		fi
		printf 'Enabled Detent Runner menu bar app (%s)\n' "$label"
		;;
	disable)
		if [[ "${DETENT_INSTALL_SKIP_LAUNCHCTL:-0}" != "1" ]] && command -v launchctl >/dev/null 2>&1; then
			launchctl bootout "$target" >/dev/null 2>&1 || true
			launchctl disable "$target" >/dev/null 2>&1 || true
		fi
		printf 'Disabled Detent Runner menu bar app (%s)\n' "$label"
		;;
	uninstall)
		if [[ "${DETENT_INSTALL_SKIP_LAUNCHCTL:-0}" != "1" ]] && command -v launchctl >/dev/null 2>&1; then
			launchctl bootout "$target" >/dev/null 2>&1 || true
		fi
		rm -f "$plist_path"
		rm -rf "$app_bundle"
		printf 'Removed Detent Runner menu bar app and LaunchAgent\n'
		;;
esac
