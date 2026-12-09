set -euo pipefail
GOTOOLCHAIN=$(awk '$1 == "toolchain" {print $2}' go.mod)
export GOTOOLCHAIN=${GOTOOLCHAIN:-auto}

script_dir=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
source "$script_dir/lib/disposable-postgres.sh"

procs=${1:?process budget required}
if ! [[ "$procs" =~ ^[1-9][0-9]*$ ]]; then
    printf 'Process budget must be a positive integer.\n' >&2
    exit 1
fi
if [ "$#" -gt 1 ]; then
    case "$2" in
        assets)
            if [ "${ASSETS_PREPARED:-false}" = true ] && [ -f static/app/conversation/app.js ] && [ -f static/css/output.css ] && [ -f static/release-notes.json ]; then
                printf 'Assets already prepared; skipping rebuild.\n'
            else
                make assets
            fi
            ;;
        app) make check-app APP_PREPARED=true TEST_PROCS="$procs" ;;
        generated) make check-generated TEST_PROCS="$procs" ;;
        migrations) make check-migrations ;;
        build) go build -p "$procs" ./... ;;
        windows-build-amd64) env GOOS=windows GOARCH=amd64 go build -p "$procs" ./... ;;
        windows-vet) env GOOS=windows GOARCH=amd64 go vet -p "$procs" ./... ;;
        windows-build-arm64) env GOOS=windows GOARCH=arm64 go build -p "$procs" ./... ;;
        vet) make vet TEST_PROCS="$procs" ;;
        lint) make lint TEST_PROCS="$procs" ;;
        race)
            trap cleanup_disposable_postgres EXIT
            start_disposable_postgres race 1024
            race_pkgs=(./...)
            if [ -n "${DETENT_RACE_SHARD:-}" ] && ordered=$(python3 scripts/check-release.py race-packages) && [ -n "$ordered" ]; then
                race_pkgs=()
                while IFS= read -r pkg; do race_pkgs+=("$pkg"); done <<< "$ordered"
            fi
            make -o generate-docs test-race TEST_PROCS="$procs" TEST_PARALLEL="${TEST_PARALLEL:-$procs}" RACE_TEST_TIMEOUT="${RACE_TEST_TIMEOUT:-14m}" RACE_PKGS="${race_pkgs[*]}"
            ;;
        hubserver-shard)
            trap cleanup_disposable_postgres EXIT
            start_disposable_postgres hubserver 2048
            pattern=$(python3 scripts/check-release.py hubserver-shard "${DETENT_HUBSERVER_SHARD:?DETENT_HUBSERVER_SHARD required}")
            env -u DETENT_API_TOKEN go test -p 1 -parallel "${TEST_PARALLEL:-12}" -timeout="${HUBSERVER_TEST_TIMEOUT:-5m}" -run "$pattern" ./internal/hubserver
            ;;
        subprocess-lifecycle) env -u DETENT_API_TOKEN go test -race ./internal/claudecode ./internal/codex -run '^(TestRunTurnCancellationKillsChildProcessGroup|TestRunTurnDetectsExitedParentWithInheritedStdout|TestLocalTransportCloseKillsChildProcessGroup|TestLocalTransportReapsChildAfterParentExits)$' -count=20 -timeout=5m ;;
        full)
            trap cleanup_disposable_postgres EXIT
            start_disposable_postgres release 2048
            pkgs=()
            if ordered=$(python3 scripts/check-release.py full-packages) && [ -n "$ordered" ]; then
                while IFS= read -r pkg; do pkgs+=("$pkg"); done <<< "$ordered"
            else
                pkgs=(./...)
            fi
            make -o generate-docs test TEST_PROCS="$procs" TEST_PARALLEL="${TEST_PARALLEL:-$procs}" TEST_TIMEOUT="${TEST_TIMEOUT:-14m}" TEST_PKGS="${pkgs[*]}"
            ;;
        security) make security ;;
        browser)
            trap cleanup_disposable_postgres EXIT
            start_disposable_postgres browser 1024
            specs=()
            if selection=$(python3 scripts/check-release.py browser-specs) && [ -n "$selection" ]; then
                while IFS= read -r spec; do specs+=("$spec"); done <<< "$selection"
            else
                specs=(tests/visual)
            fi
            bash scripts/check-browser.sh "$procs" true "${specs[@]}"
            ;;
        *) printf 'Unknown release step: %s\n' "$2" >&2; exit 1 ;;
    esac
    exit
fi

started=$SECONDS
finish_release() {
    local result=$1
    printf 'check-release finished: exit=%s wall=%ss\n' "$result" "$((SECONDS - started))"
}
trap 'finish_release "$?"' EXIT
python3 scripts/check-release.py "$procs"
