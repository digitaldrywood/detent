#!/usr/bin/env bash
set -euo pipefail

usage() {
  cat <<'EOF' >&2
usage: scripts/release-publish-prometheus.sh <vX.Y.Z> [--deploy] [--promote-main] [--no-tag]

Builds, Apple-signs/notarizes (quill), minisign-signs, and publishes a Detent release
entirely on Prometheus ($0 GitHub Actions, ~2-3m) from /mnt/ci-tmp.

Options:
  --deploy        Stream built linux/amd64 Hub binary directly from Prometheus to friday
                  and verify https://cloud.detent.build/health.
  --promote-main  Promote verified tag vX.Y.Z to origin/main via PR and verify tree match.
  --no-tag        Require tag vX.Y.Z to already exist on origin instead of creating it.

Required signing files on Prometheus (~/.config/detent-release-signing/, mode 0700/0600):
  developer-id.p12         Apple Developer ID Application certificate
  p12-password.txt         Password for developer-id.p12
  AuthKey_TD47X8K82W.p8    App Store Connect API private key (Key ID TD47X8K82W)
  detent-release.key       Active minisign secret key
  signing.env              Exports MINISIGN_PASSWORD and MACOS_NOTARY_ISSUER_ID
EOF
  exit 2
}

if [ $# -lt 1 ]; then
  usage
fi

version="$1"
shift

deploy=0
promote_main=0
create_tag=1
while [ $# -gt 0 ]; do
  case "$1" in
    --deploy) deploy=1 ;;
    --promote-main) promote_main=1 ;;
    --no-tag) create_tag=0 ;;
    -h|--help) usage ;;
    *) echo "unknown argument: $1" >&2; usage ;;
  esac
  shift
done

if [[ ! "$version" =~ ^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$ ]]; then
  echo "invalid version '$version' (expected vX.Y.Z)" >&2
  exit 2
fi
series="v${BASH_REMATCH[1]}.${BASH_REMATCH[2]}"
release_branch="release/${series}"
repo="${DETENT_RELEASE_REPO:-digitaldrywood/detent}"
signing_dir="${DETENT_PROMETHEUS_SIGNING_DIR:-\$HOME/.config/detent-release-signing}"

repo_root="$(git rev-parse --show-toplevel)"
cd "$repo_root"

# Resolve Prometheus host (Tailscale primary, LAN fallback).
host="${DETENT_PROMETHEUS_HOST:-prometheus}"
if ! ssh -o ConnectTimeout=5 -o BatchMode=yes "$host" true 2>/dev/null; then
  fallback="${DETENT_PROMETHEUS_FALLBACK_HOST:-loganlanou@192.168.1.56}"
  echo "SSH to ${host} failed; falling back to ${fallback}" >&2
  host="$fallback"
  ssh -o ConnectTimeout=5 -o BatchMode=yes "$host" true
fi

# Resolve release branch SHA and ensure annotated tag exists on origin.
git fetch origin "$release_branch" --tags --quiet
sha="$(git rev-parse "origin/${release_branch}^{commit}")"
echo "Release ${version} -> ${release_branch} @ ${sha} (host=${host})"

if git ls-remote --exit-code origin "refs/tags/${version}" >/dev/null 2>&1; then
  tag_sha="$(git rev-parse "refs/tags/${version}^{commit}")"
  if [ "$tag_sha" != "$sha" ]; then
    echo "error: tag ${version} points to ${tag_sha}, expected ${release_branch} head ${sha}" >&2
    exit 1
  fi
  echo "Tag ${version} already exists on ${sha}"
else
  if [ "$create_tag" -eq 0 ]; then
    echo "error: tag ${version} does not exist on origin (--no-tag set)" >&2
    exit 1
  fi
  status_json="$(gh api "repos/${repo}/commits/${sha}/status")"
  plat_id="$(jq -r '.statuses[] | select(.context=="platform-full-ci" and .state=="success") | .id' <<< "$status_json" | head -n 1)"
  sched_id="$(jq -r '.statuses[] | select(.context=="scheduled-full-ci" and .state=="success") | .id' <<< "$status_json" | head -n 1)"
  if [ -z "$plat_id" ] || [ -z "$sched_id" ]; then
    echo "error: missing passing platform-full-ci or scheduled-full-ci status on ${sha} for release provenance tag" >&2
    exit 1
  fi
  tag_msg="$(printf 'Validated release build %s\n\n<!-- detent-release-provenance:{"schema":1,"repository":"%s","tag":"%s","commit":"%s","checks":[{"name":"platform-full-ci","status":"completed","conclusion":"success","status_id":%s},{"name":"scheduled-full-ci","status":"completed","conclusion":"success","status_id":%s}]} -->\n' "$version" "$repo" "$version" "$sha" "$plat_id" "$sched_id")"
  git tag -a "$version" "$sha" -m "$tag_msg"
  git push origin "refs/tags/${version}"
  echo "Created and pushed annotated tag ${version} -> ${sha}"
fi

remote_work="/mnt/ci-tmp/detent-release-publish.${version}.$$"
cleanup_remote() {
  ssh "$host" "rm -rf '${remote_work}'" 2>/dev/null || true
}
trap cleanup_remote EXIT

# Build, sign, notarize, and publish on Prometheus in /mnt/ci-tmp.
ssh "$host" "bash -s" -- "$repo" "$version" "$sha" "$remote_work" "$signing_dir" <<'REMOTE'
set -euo pipefail
repo="$1"
version="$2"
sha="$3"
remote_work="$4"
signing_dir="$(eval echo "$5")"

export PATH="$HOME/.local/bin:$HOME/go/bin:/usr/local/go/bin:$HOME/.local/share/mise/shims:$PATH"

for cmd in git go node npm gh goreleaser quill minisign jq python3; do
  if ! command -v "$cmd" >/dev/null 2>&1; then
    echo "error: missing required tool '$cmd' on $(hostname)" >&2
    exit 1
  fi
done

for f in developer-id.p12 p12-password.txt AuthKey_TD47X8K82W.p8 detent-release.key signing.env; do
  if [ ! -f "${signing_dir}/${f}" ]; then
    echo "error: missing required signing file ${signing_dir}/${f} on $(hostname)" >&2
    exit 1
  fi
done

# shellcheck disable=SC1090
source "${signing_dir}/signing.env"
if [ -z "${MINISIGN_PASSWORD:-}" ]; then
  echo "error: MINISIGN_PASSWORD is not set in ${signing_dir}/signing.env" >&2
  exit 1
fi
if [ -z "${MACOS_NOTARY_ISSUER_ID:-}" ]; then
  echo "error: MACOS_NOTARY_ISSUER_ID is not set in ${signing_dir}/signing.env" >&2
  exit 1
fi

mkdir -p "$remote_work/tmp"
export TMPDIR="$remote_work/tmp"
export TMP="$remote_work/tmp"
export TEMP="$remote_work/tmp"
export RUNNER_TEMP="$remote_work/tmp"
export GOTOOLCHAIN=local

# Reuse persistent bare/mirror repo cache if present, else clone cleanly.
cache_repo="$HOME/.cache/detent-release-repo.git"
if [ ! -d "$cache_repo" ]; then
  mkdir -p "$(dirname "$cache_repo")"
  git clone --mirror "https://github.com/${repo}.git" "$cache_repo"
else
  git --git-dir="$cache_repo" fetch --prune --tags origin
fi

git clone --shared "$cache_repo" "$remote_work/src"
cd "$remote_work/src"
git remote set-url origin "https://github.com/${repo}.git"
git fetch --force origin "+refs/tags/${version}:refs/tags/${version}"
git checkout --detach "refs/tags/${version}"
test "$(git rev-parse HEAD)" = "$sha"

# Generate release provenance JSON (exact same contract as release.yml).
tag_message="$RUNNER_TEMP/detent-release-tag-message"
check_runs="$RUNNER_TEMP/detent-release-check-runs.json"
statuses="$RUNNER_TEMP/detent-release-statuses.json"
rulesets="$RUNNER_TEMP/detent-release-rulesets.json"
default_branch="$(gh api "repos/${repo}" --jq '.default_branch')"
default_branch_ref="refs/heads/${default_branch}"

gh api --paginate --slurp -H "Accept: application/vnd.github+json" \
  "repos/${repo}/commits/${sha}/check-runs?filter=all&per_page=100" |
  jq '{total_count: .[0].total_count, check_runs: [.[].check_runs[]]}' > "$check_runs"
gh api "repos/${repo}/commits/${sha}/status?per_page=100" > "$statuses"
scripts/collect-release-rulesets.sh "$repo" "$rulesets"
git for-each-ref --format='%(contents)' "refs/tags/${version}" > "$tag_message"

mkdir -p tmp
go run ./tools/releaseprovenance \
  -repository "$repo" \
  -tag "$version" \
  -commit "$sha" \
  -default-branch-ref "$default_branch_ref" \
  -tag-message "$tag_message" \
  -github-check-runs "$check_runs" \
  -github-statuses "$statuses" \
  -github-rulesets "$rulesets" \
  -required-check-names-json '["platform-full-ci","scheduled-full-ci"]' \
  -output tmp/detent_release_provenance.json

# Derive local GoReleaser config omitting only GitHub-OIDC cosign (minisign + quill stay active).
python3 - <<'PY'
from pathlib import Path
lines = Path(".goreleaser.yaml").read_text().splitlines(keepends=True)
out = []
skip = False
for line in lines:
    if line.startswith("  - id: cosign"):
        skip = True
        continue
    if skip:
        if line.startswith("  - ") or (line and not line[0].isspace()):
            skip = False
        else:
            continue
    out.append(line)
Path("tmp/goreleaser-local.yaml").write_text("".join(out))
PY

gh_token="$(gh auth token)"
export GITHUB_TOKEN="$gh_token"
export HOMEBREW_TAP_GITHUB_TOKEN="$gh_token"
export GORELEASER_CURRENT_TAG="$version"
export MINISIGN_KEY_FILE="${signing_dir}/detent-release.key"
export MINISIGN_PASSWORD
export QUILL_SIGN_P12="$(base64 -w 0 "${signing_dir}/developer-id.p12")"
export QUILL_SIGN_PASSWORD="$(tr -d '\r\n' < "${signing_dir}/p12-password.txt")"
export QUILL_NOTARY_KEY="$(base64 -w 0 "${signing_dir}/AuthKey_TD47X8K82W.p8")"
export QUILL_NOTARY_KEY_ID="${MACOS_NOTARY_KEY_ID:-TD47X8K82W}"
export QUILL_NOTARY_ISSUER="$MACOS_NOTARY_ISSUER_ID"

echo "=== Running GoReleaser (build + quill Apple sign/notarize + minisign + GitHub Release) ==="
goreleaser release --clean -f tmp/goreleaser-local.yaml

binaries=(tmp/goreleaser/detent_linux_amd64*/detent)
test "${#binaries[@]}" -eq 1
cp "${binaries[0]}" "$remote_work/detent-hub-linux-amd64"
ls -lh "$remote_work/detent-hub-linux-amd64"
REMOTE

echo "=== Verifying GitHub Release ${version} assets ==="
gh release view "$version" --repo "$repo" --json tagName,url,assets \
  --jq '{tag: .tagName, url: .url, asset_count: (.assets | length)}'

if [ "$deploy" -eq 1 ]; then
  echo "=== Streaming Hub binary from ${host} to friday ==="
  ssh "$host" "cat '${remote_work}/detent-hub-linux-amd64'" | \
    ssh friday "sudo -n env SSH_ORIGINAL_COMMAND=\"deploy ${sha}\" /opt/detent-hub/deploy-from-ci.sh"
  echo "=== Verifying https://cloud.detent.build/health ==="
  curl -fsSL https://cloud.detent.build/health
  echo ""
fi

if [ "$promote_main" -eq 1 ]; then
  echo "=== Promoting ${version} (${sha}) to origin/main ==="
  git fetch origin main --tags --quiet
  git push origin "${sha}:refs/heads/promote/${version}"
  pr_url="$(gh pr create --repo "$repo" --base main --head "promote/${version}" \
    --title "Promote ${version} to main" \
    --body "Promotes verified production release ${version} (${sha}) to main after Prometheus publish and /health verification.")"
  echo "PR: ${pr_url}"
  gh pr merge "$pr_url" --repo "$repo" --merge --delete-branch
  git fetch origin main --tags --quiet
  test "$(git rev-parse origin/main^{tree})" = "$(git rev-parse "${version}^{tree}")"
  echo "TREE_MATCH=OK"
fi
