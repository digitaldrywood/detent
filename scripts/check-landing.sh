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

script_dir=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
source "$script_dir/lib/disposable-postgres.sh"
ensure_disposable_postgres_path

landing_stage="initialize"
finish_landing() {
    local result=$1
    cleanup_disposable_postgres
    if [ "$result" -ne 0 ]; then
        printf 'FAIL\tcheck-landing\t%s (exit %s)\n' "$landing_stage" "$result" >&2
    fi
}
trap 'finish_landing "$?"' EXIT

landing_stage="select Go packages and assets"
selection=$(python3 - "$base" "$head" <<'PY'
import json
import os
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
wide = any(path in ("go.mod", "go.sum") for path in changed)
validation_recipes = {"Makefile", "scripts/check-landing.sh"}
module = next((name for name, package in packages.items() if Path(package["Dir"]) == root), "")
embedded_recipes = validation_recipes.intersection(packages.get(module, {}).get("EmbedFiles", []))
changed_recipes = embedded_recipes.intersection(changed)
direct = set()
lint = set()
prefixes = {}
for name, package in packages.items():
    directory = Path(package["Dir"]).relative_to(root).as_posix()
    prefix = "" if directory == "." else directory + "/"
    prefixes[name] = prefix
    if changed_recipes and directory == "internal/workspace/validationcmd":
        direct.add(name)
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

selected = set(packages) if wide else direct

asset_prefixes = (
    "web/", "static/", "internal/dashboard/", "internal/web/templates/",
    "internal/releasenotes/", "tools/releasenotes/",
)
asset_names = {"Makefile", "package.json", "package-lock.json", "go.mod", "go.sum"}
asset_suffixes = (".templ", "_templ.go", ".css", ".ts", ".tsx", ".js", ".jsx")
doc_prefixes = ("internal/config/", "internal/policy/", "docs/", "cmd/detent/doc")

def all_transitive_imports(package):
    seen = set(package.get("Imports", []))
    seen.update(package.get("Deps", []))
    for imp in package.get("TestImports", []) + package.get("XTestImports", []):
        seen.add(imp)
        if imp in packages:
            seen.update(packages[imp].get("Deps", []))
    return seen

assets_missing = os.path.isfile("web/conversation/package.json") and not (
    os.path.isfile("static/app/conversation/index.html") and os.path.isfile("static/css/output.css")
)
static_import = (module + "/static") if module else "static"
selected_uses_static = any(
    name == static_import or static_import in all_transitive_imports(packages[name])
    for name in selected
)
needs_assets = wide or (assets_missing and selected_uses_static) or any(
    path in asset_names or path.startswith(asset_prefixes) or path.endswith(asset_suffixes)
    for path in changed
)
needs_docs = wide or any(path.startswith(doc_prefixes) for path in changed)

def uses_postgres(package):
    return any(
        "pgx" in imp or "pgtest" in imp or "postgres" in imp
        for imp in all_transitive_imports(package)
    )

needs_postgres = wide or any(uses_postgres(packages[name]) for name in selected)
app_changed = [
    path[len("web/conversation/"):]
    for path in changed
    if path.startswith("web/conversation/")
]
app_wide_files = {
    "package.json",
    "package-lock.json",
    "tsconfig.json",
    "vite.config.ts",
    "vitest.config.ts",
    "src/app/work/lib/boardSchema.ts",
    "src/app/lib/queryCache.ts",
}
app_wide = wide or any(
    rel in app_wide_files
    or rel.startswith(("src/contracts/", "tests/setup"))
    or rel.endswith(".config.ts")
    or rel.endswith(".config.js")
    for rel in app_changed
)
needs_app_test = bool(app_changed)
needs_deploy_hub_test = wide or any(path.startswith("deploy/hub/") for path in changed)

if wide:
    print("wide\t./...")
if needs_assets:
    print("meta\tassets")
if needs_app_test:
    print("meta\t" + ("app_test_full" if app_wide else "app_test_related"))
    for rel in sorted(app_changed):
        print("app_file\t" + rel)
if needs_deploy_hub_test:
    print("meta\tdeploy_hub_test")
if needs_docs:
    print("meta\tdocs")
if needs_postgres:
    print("meta\tpostgres")
for scope, names in (("test", selected), ("lint", set(packages) if wide else lint)):
    directories = {Path(packages[name]["Dir"]).relative_to(root).as_posix() for name in names}
    for directory in sorted(directories):
        print(scope + "\t" + ("." if directory == "." else "./" + directory))
PY
)
test_packages=()
lint_packages=()
app_files=()
lint_scope=(--new-from-rev="$base" --whole-files)
is_wide="no"
needs_assets="no"
app_test_mode="no"
needs_deploy_hub_test="no"
needs_docs="no"
needs_postgres="no"
while IFS=$'\t' read -r scope package; do
    case "$scope" in
        test) test_packages+=("$package") ;;
        lint) lint_packages+=("$package") ;;
        app_file) app_files+=("$package") ;;
        wide) is_wide="yes"; lint_scope=() ;;
        meta)
            case "$package" in
                assets) needs_assets="yes" ;;
                app_test_full) app_test_mode="full" ;;
                app_test_related) app_test_mode="related" ;;
                deploy_hub_test) needs_deploy_hub_test="yes" ;;
                docs) needs_docs="yes" ;;
                postgres) needs_postgres="yes" ;;
            esac
            ;;
    esac
done <<< "$selection"
make_targets=()
if [ "$needs_assets" = "yes" ]; then
    make_targets+=(assets)
fi
if [ "$needs_docs" = "yes" ]; then
    make_targets+=(generate-docs)
fi
if [ "${#make_targets[@]}" -gt 0 ]; then
    landing_stage="build assets and configuration docs"
    python3 - "$procs" "${make_targets[@]}" <<'PY'
import subprocess
import sys

procs = sys.argv[1]
targets = sys.argv[2:]
limit = 16 * 1024
tail = bytearray()
truncated = False
with subprocess.Popen(
    ["make", "-j1", *targets, f"TEST_PROCS={procs}"],
    stdout=subprocess.PIPE,
    stderr=subprocess.STDOUT,
) as build:
    while chunk := build.stdout.read(8192):
        tail.extend(chunk)
        if len(tail) > limit:
            truncated = True
            del tail[:-limit]
    status = build.wait()

if status:
    if truncated:
        sys.stdout.buffer.write(b"[earlier asset build output truncated]\n")
    sys.stdout.buffer.write(tail)
    sys.exit(status if status > 0 else 128 - status)
PY
    printf 'Landing targets (%s) built successfully.\n' "${make_targets[*]}"
fi
if [ "$app_test_mode" = "full" ]; then
    landing_stage="run web conversation tests"
    make -j1 app-test APP_PREPARED=true TEST_PROCS="$procs"
elif [ "$app_test_mode" = "related" ] && [ "${#app_files[@]}" -gt 0 ] && [ -f "web/conversation/package.json" ]; then
    landing_stage="run related web conversation tests"
    if [ ! -d "web/conversation/node_modules" ]; then
        (cd web/conversation && npm ci)
    fi
    (cd web/conversation && npm run typecheck && npx vitest related --run --passWithNoTests --maxWorkers="$procs" "${app_files[@]}")
fi
if [ "$needs_deploy_hub_test" = "yes" ]; then
    landing_stage="run deploy/hub tests"
    python3 -m unittest discover -s deploy/hub -p '*_test.py' -v
fi
if [ "${#test_packages[@]}" -gt 0 ]; then
    landing_stage="build Go packages"
    go build -p "$procs" ./...
    printf 'Landing test packages: %s\n' "${test_packages[*]}"
    test_flags=(-p "$procs" -short -timeout=30m)
    if [ "$needs_postgres" = "yes" ]; then
        landing_stage="start PostgreSQL test fixture"
        start_disposable_postgres landing 512
    fi
    landing_stage="run Go short tests"
    env -u DETENT_API_TOKEN go test "${test_flags[@]}" "${test_packages[@]}"
fi
if [ "${#lint_packages[@]}" -gt 0 ]; then
    landing_stage="prepare pinned linter"
    make -j1 "$linter" TEST_PROCS="$procs"
    landing_stage="lint changed Go files"
    env GOMAXPROCS="$procs" "$linter" run --allow-parallel-runners --concurrency="$procs" --timeout=5m ${lint_scope[@]+"${lint_scope[@]}"} "${lint_packages[@]}"
fi
