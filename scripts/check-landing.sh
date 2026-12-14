set -euo pipefail

base_ref=${1:?base ref required}
procs=${2:?process budget required}
linter=${3:?linter path required}
if ! [[ "$procs" =~ ^[1-9][0-9]*$ ]]; then
    printf 'Process budget must be a positive integer.\n' >&2
    exit 1
fi
export GOMAXPROCS="$procs"
GOTOOLCHAIN=$(awk '$1 == "toolchain" {print $2}' go.mod)
export GOTOOLCHAIN=${GOTOOLCHAIN:-auto}

pinned_workspace_comparison() {
    [[ "$base_ref" == origin/develop && -n "${DETENT_WORKSPACE:-}" && . -ef "$DETENT_WORKSPACE" &&
        -f .git/info/attributes && -f .git/FETCH_HEAD ]] || return 1
    local attributes branch remotes head_record base_record extra candidate prefix
    IFS= read -r attributes < .git/info/attributes &&
        [[ "$attributes" == '* -ident -text -filter -working-tree-encoding' ]] || return 1
    branch=$(git branch --show-current) && [[ -z "$branch" ]] || return 1
    remotes=$(git remote) && [[ -z "$remotes" ]] || return 1
    {
        IFS= read -r head_record &&
        IFS= read -r base_record &&
        ! IFS= read -r extra && [[ -z "$extra" ]]
    } < .git/FETCH_HEAD || return 1
    candidate=${base_record%%$'\t'*}
    [[ "$candidate" =~ ^[0-9a-f]+$ && ${#candidate} -eq ${#head} && "$candidate" != "$head" ]] || return 1
    prefix="$head"$'\t\t'"'$head' of "
    [[ "$head_record" == "$prefix/"* &&
        "$base_record" == "$candidate"$'\t\t'"'$candidate' of ${head_record#"$prefix"}" ]] || return 1
    git rev-parse --verify --end-of-options "${candidate}^{commit}"
}

head=$(git rev-parse --verify 'HEAD^{commit}')
if ! base_head=$(git rev-parse --verify --end-of-options "${base_ref}^{commit}" 2>/dev/null) &&
    ! base_head=$(pinned_workspace_comparison); then
    printf 'Could not resolve landing comparison %s in this checkout.\n' "$base_ref" >&2
    exit 128
fi
if ! base=$(git merge-base --all "$base_head" "$head"); then
    printf 'Landing head %s has no merge base with landing target %s; fetch the shared history before validating.\n' "$head" "$base_head" >&2
    exit 1
fi
if [[ $base == *$'\n'* ]]; then
    base=$base_head
fi
printf 'Landing comparison: base=%s head=%s target=%s\n' "$base" "$head" "$base_head"

landing_stage="initialize"
finish_landing() {
    local result=$1
    if [ "$result" -ne 0 ]; then
        printf 'FAIL\tcheck-landing\t%s (exit %s)\n' "$landing_stage" "$result" >&2
    fi
}
trap 'finish_landing "$?"' EXIT

landing_stage="select changed Go packages"
selection=$(python3 - "$base" "$head" <<'PY'
import json
from pathlib import Path
import subprocess
import sys

base, head = sys.argv[1:]
changed = [
    p for p in subprocess.check_output(
        ["git", "diff", "--name-only", "--no-renames", "-z", base, head]
    ).decode().split("\0")
    if p
]
if not changed:
    sys.exit(0)

raw = subprocess.check_output(["go", "list", "-json", "./..."]).decode()
decoder = json.JSONDecoder()
packages = {}
while raw.strip():
    raw = raw.lstrip()
    package, end = decoder.raw_decode(raw)
    raw = raw[end:]
    packages[package["ImportPath"]] = package
root = Path.cwd()
direct = set()
lint = set()
prefixes = {}
for name, package in packages.items():
    directory = Path(package["Dir"]).relative_to(root).as_posix()
    prefix = "" if directory == "." else directory + "/"
    prefixes[name] = prefix
    for path in changed:
        if path.startswith(prefix):
            relative = path[len(prefix):]
            if relative.endswith(".go") and "/" not in relative:
                direct.add(name)
                lint.add(name)
            if relative.startswith("testdata/") or relative in package.get("EmbedFiles", []) + package.get("TestEmbedFiles", []) + package.get("XTestEmbedFiles", []):
                direct.add(name)
for path in changed:
    if not path.endswith(".go"):
        owner = max((name for name, prefix in prefixes.items() if path.startswith(prefix)), key=lambda name: len(prefixes[name]), default=None)
        if owner:
            direct.add(owner)
has_go_changes = any(path.endswith(".go") or path in ("go.mod", "go.sum") for path in changed)
if has_go_changes:
    print("meta\tgo")
for scope, names in (("test", direct), ("lint", lint)):
    directories = {Path(packages[name]["Dir"]).relative_to(root).as_posix() for name in names}
    for directory in sorted(directories):
        print(scope + "\t" + ("." if directory == "." else "./" + directory))
PY
)
test_packages=()
lint_packages=()
has_go_changes="no"
while IFS=$'\t' read -r scope package; do
    case "$scope" in
        test) test_packages+=("$package") ;;
        lint) lint_packages+=("$package") ;;
        meta)
            if [ "$package" = "go" ]; then
                has_go_changes="yes"
            fi
            ;;
    esac
done <<< "$selection"

if [ "$has_go_changes" = "yes" ] || [ "${#test_packages[@]}" -gt 0 ]; then
    landing_stage="build Go packages"
    go build -p "$procs" ./...
fi
if [ "${#test_packages[@]}" -gt 0 ]; then
    landing_stage="vet changed Go packages"
    go vet "${test_packages[@]}"
    printf 'Landing test packages: %s\n' "${test_packages[*]}"
    landing_stage="run Go unit tests"
    pg_mode="${DETENT_TEST_POSTGRES:-binary}"
    if [ "$pg_mode" = "binary" ] && ! command -v initdb >/dev/null 2>&1; then
        pg_search_root="${DETENT_POSTGRES_SEARCH_ROOT:-/usr/lib/postgresql}"
        for pg_bin in "$pg_search_root"/*/bin /opt/homebrew/opt/postgresql@*/bin /usr/local/opt/postgresql@*/bin; do
            if [ -x "$pg_bin/initdb" ]; then
                export PATH="$pg_bin:$PATH"
                break
            fi
        done
    fi
    env -u DETENT_API_TOKEN DETENT_TEST_POSTGRES="$pg_mode" go test -p "$procs" -short -timeout=5m "${test_packages[@]}"
elif [ "$has_go_changes" = "yes" ]; then
    landing_stage="vet Go packages"
    go vet ./...
fi
if [ "${#lint_packages[@]}" -gt 0 ]; then
    if [ ! -x "$linter" ]; then
        landing_stage="prepare pinned linter"
        make -j1 "$linter" TEST_PROCS="$procs"
    fi
    landing_stage="lint changed Go files"
    env GOMAXPROCS="$procs" "$linter" run --allow-parallel-runners --concurrency="$procs" --timeout=5m --new-from-rev="$base" --whole-files "${lint_packages[@]}"
fi
if [ "$(git rev-parse --verify 'HEAD^{commit}')" != "$head" ]; then
    printf 'Landing head changed during validation.\n' >&2
    exit 1
fi
