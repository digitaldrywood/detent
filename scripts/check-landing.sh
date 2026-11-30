set -euo pipefail

if [ "${1:-}" != --supervised ]; then
    exec python3 scripts/check-landing.py supervise "$0" "$@"
fi
shift

base_ref=${1:?base ref required}
procs=${2:?process budget required}
linter=${3:?linter path required}
if ! [[ "$procs" =~ ^[1-9][0-9]*$ ]]; then
    printf 'Process budget must be a positive integer.\n' >&2
    exit 1
fi
export GOMAXPROCS=1
GOTOOLCHAIN=$(awk '$1 == "toolchain" {print $2}' go.mod)
export GOTOOLCHAIN=${GOTOOLCHAIN:-auto}
source scripts/check-evidence.sh

head=$(git rev-parse --verify 'HEAD^{commit}')
base_head=$(git rev-parse --verify "${base_ref}^{commit}")
if ! base=$(git merge-base --all "$base_head" "$head"); then
    printf 'Landing head %s has no merge base with landing target %s; fetch the shared history before validating.\n' "$head" "$base_head" >&2
    exit 1
fi
if [[ $base == *$'\n'* ]]; then
    printf 'Landing head %s has several merge bases with landing target %s; comparing against the target.\n' "$head" "$base_head"
    base=$base_head
fi
printf 'Landing comparison: base=%s head=%s target=%s\n' "$base" "$head" "$base_head"

if [ -z "${TMPDIR:-}" ] || [ ! -d "$TMPDIR" ] || [ ! -w "$TMPDIR" ]; then
    printf 'Landing PostgreSQL tests require a writable job TMPDIR.\n' >&2
    exit 1
fi
if ! command -v initdb >/dev/null || ! command -v postgres >/dev/null; then
    if command -v pg_config >/dev/null; then
        if postgres_bin=$(pg_config --bindir) && [ -d "$postgres_bin" ]; then
            export PATH="$postgres_bin:$PATH"
        fi
    fi
fi
for postgres_tool in initdb postgres; do
    if ! command -v "$postgres_tool" >/dev/null; then
        printf 'Landing PostgreSQL tests require %s in the job PATH or pg_config bindir.\n' "$postgres_tool" >&2
        exit 1
    fi
done
export DETENT_TEST_POSTGRES=binary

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
module = next((name for name, package in packages.items() if Path(package["Dir"]) == root), "")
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

if wide:
    print("wide\t./...")
if needs_assets:
    print("meta\tassets")
if needs_docs:
    print("meta\tdocs")
for scope, names in (("test", selected), ("lint", set(packages) if wide else lint)):
    for name in sorted(names):
        directory = Path(packages[name]["Dir"]).relative_to(root).as_posix()
        print(scope + "\t" + ("." if directory == "." else "./" + directory))
PY
)
test_packages=()
lint_packages=()
lint_scope=(--new-from-rev="$base" --whole-files)
needs_assets="no"
needs_docs="no"
while IFS=$'\t' read -r scope package; do
    case "$scope" in
        test) test_packages+=("$package") ;;
        lint) lint_packages+=("$package") ;;
        wide) lint_scope=() ;;
        meta)
            case "$package" in
                assets) needs_assets="yes" ;;
                docs) needs_docs="yes" ;;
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
    check_with_evidence assets make -j1 "${make_targets[@]}" TEST_PROCS="$procs"
fi
if [ "${#test_packages[@]}" -gt 0 ]; then
    check_with_evidence build go build -p "$procs" ./...
    while IFS= read -r package; do
        if ! [[ " ${test_packages[*]+${test_packages[*]}} " == *" $package "* ]]; then
            test_packages+=("$package")
        fi
    done < <(python3 scripts/check-landing.py packages)
    sorted_packages=()
    while IFS= read -r package; do
        sorted_packages+=("$package")
    done < <(printf '%s\n' "${test_packages[@]}" | sort)
    test_packages=("${sorted_packages[@]}")
    printf 'Landing test packages: %s\n' "${test_packages[*]}"
    package_digest=$(python3 scripts/check-landing.py digest "${test_packages[@]}")
    DETENT_LANDING_PACKAGES=$(printf '%s\n' "${test_packages[@]}") check_with_evidence unit-short python3 scripts/check-landing.py tests --package-count="${#test_packages[@]}" --package-sha256="$package_digest" -p "$procs" -short -timeout=30m
fi
if [ "${#lint_packages[@]}" -gt 0 ]; then
    make -j1 "$linter" TEST_PROCS="$procs"
    check_with_evidence lint env GOMAXPROCS="$procs" "$linter" run --allow-parallel-runners --concurrency="$procs" --timeout=5m ${lint_scope[@]+"${lint_scope[@]}"} "${lint_packages[@]}"
fi
if [ "$(git rev-parse --verify 'HEAD^{commit}')" != "$head" ]; then
    printf 'Landing head changed during validation.\n' >&2
    exit 1
fi
