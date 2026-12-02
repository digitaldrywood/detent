set -euo pipefail
procs=${1:?process budget required}
app_prepared=${2:?app preparation state required}
shift 2
if [ "$#" -eq 0 ]; then
    printf 'UI sources unchanged; skipping browser specs.\n'
    exit 0
fi
script_dir=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
source "$script_dir/lib/disposable-postgres.sh"
started=$SECONDS
finish_browser() {
    local result=$1
    cleanup_disposable_postgres
    printf 'Affected browser specs finished: exit=%s wall=%ss\n' "$result" "$((SECONDS - started))"
}
trap 'finish_browser "$?"' EXIT
printf 'Affected browser specs:\n'
printf '  %s\n' "$@"
start_disposable_postgres browser 1024
if [ "$app_prepared" != true ]; then
    make assets generate-docs
fi
mkdir -p tmp
go test -p "$procs" -tags=detent_hostedpreview -c -o tmp/hubserver-preview.test ./internal/hubserver &
pid_hub=$!
go test -p "$procs" -tags=detent_hostedpreview -c -o tmp/entry-preview.test ./internal/cloudentry &
pid_entry=$!
node_modules/.bin/playwright install chromium &
pid_pw=$!
wait "$pid_hub"
wait "$pid_entry"
wait "$pid_pw"
DETENT_HOSTED_PREVIEW_BINARY="$PWD/tmp/hubserver-preview.test" \
DETENT_ENTRY_PREVIEW_BINARY="$PWD/tmp/entry-preview.test" \
node_modules/.bin/playwright test --workers="$procs" --retries=0 --max-failures=0 "$@"
