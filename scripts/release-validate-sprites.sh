#!/usr/bin/env bash
set -euo pipefail

branch="${1:-}"
if [ "$#" -ne 1 ] || { [ "$branch" != develop ] && [[ ! "$branch" =~ ^release/v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$ ]]; }; then
  echo "Usage: scripts/release-validate-sprites.sh develop|release/vX.Y" >&2
  exit 1
fi

org="${DETENT_SPRITE_ORG:-detent-admin-sprites-2}"
sprites=(
  "${DETENT_RELEASE_SPRITE_1:-detent-release-ci}"
  "${DETENT_RELEASE_SPRITE_2:-detent-release-ci-2}"
  "${DETENT_RELEASE_SPRITE_3:-detent-release-ci-3}"
  "${DETENT_RELEASE_SPRITE_4:-detent-release-ci-4}"
  "${DETENT_RELEASE_SPRITE_5:-detent-release-ci-7}"
  "${DETENT_RELEASE_SPRITE_6:-detent-release-ci-8}"
)
modes=(
  "lint-build"
  "app-browser"
  "race-1"
  "race-2"
  "full-2"
  "full-1"
)

script_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd -P)"
root="$(cd "$script_dir/.." && git rev-parse --show-toplevel)"
cd "$root"

git fetch origin "+refs/heads/$branch:refs/remotes/origin/$branch"
sha="$(git rev-parse --verify "refs/remotes/origin/$branch^{commit}")"
repository="$(gh repo view --json nameWithOwner --jq .nameWithOwner)"
context=scheduled-full-ci
if [ "$branch" = develop ]; then context=develop-full-ci; fi

log_dir="$(mktemp -d "${TMPDIR:-/tmp}/detent-sprite-fanout.XXXXXX")"
now="$(date -u +%s)"
status_json="$(gh api "repos/$repository/commits/$sha/status" 2>/dev/null || true)"
passed_lanes=""
if [ -n "$status_json" ]; then
  passed_lanes="$(jq -r --argjson now "$now" '
    (.statuses // [])[]
    | select(
        .state == "success"
        and ((.created_at | strings | fromdateiso8601?) as $ts
             | $ts != null and $ts <= $now and $ts >= ($now - 86400))
      )
    | .context
  ' <<< "$status_json" 2>/dev/null || true)"
fi
platform_fresh=0
if printf '%s\n' "$passed_lanes" | grep -Fxq "platform-full-ci"; then
  platform_fresh=1
fi
if [ "$platform_fresh" -eq 0 ]; then
  passed_lanes=""
fi
echo "Fan-out validating $branch @ $sha across 6 Sprites:"
for idx in "${!sprites[@]}"; do
  lane_ctx="sprite-ci/${modes[$idx]}"
  if printf '%s\n' "$passed_lanes" | grep -Fxq "$lane_ctx"; then
    echo "  ${sprites[$idx]} -> ${modes[$idx]} (SKIP: already green on $sha)"
  else
    echo "  ${sprites[$idx]} -> ${modes[$idx]}"
  fi
done
echo "Logs: $log_dir"

gh api -X POST "repos/$repository/statuses/$sha" -f context="$context" -f state=pending -f description="Sprite 9-way fan-out validation running" >/dev/null

run_on_sprite() {
  local sprite="$1" mode="$2" log_file="$3"
  local remote_cmd
  remote_cmd=$(cat <<'EOF'
set -euo pipefail
sudo mkdir -p /mnt/cgroup2 /mnt/ci-tmp
if ! mountpoint -q /mnt/cgroup2; then
  sudo mount -t cgroup2 none /mnt/cgroup2
fi
if ! mountpoint -q /mnt/ci-tmp; then
  sudo mount -t tmpfs -o size=12G,mode=1777 tmpfs /mnt/ci-tmp
else
  sudo rm -rf /mnt/ci-tmp/* 2>/dev/null || true
  sudo mount -o remount,size=12G /mnt/ci-tmp 2>/dev/null || true
fi
sudo rmdir /mnt/cgroup2/sprite-system/detent-release-ci/detent-validation-* 2>/dev/null || true
sudo mkdir -p /mnt/cgroup2/sprite-system/detent-release-ci/detent-runner
python3 -c 'b = bytes([1]) * (6 * 1024 * 1024 * 1024); del b' 2>/dev/null || true
echo "+memory +pids" | sudo tee /mnt/cgroup2/cgroup.subtree_control >/dev/null || true
echo "+memory +pids" | sudo tee /mnt/cgroup2/sprite-system/cgroup.subtree_control >/dev/null || true
echo "+memory +pids" | sudo tee /mnt/cgroup2/sprite-system/detent-release-ci/cgroup.subtree_control >/dev/null
sudo chown -R sprite:sprite /mnt/cgroup2/sprite-system/detent-release-ci
chmod 700 /home/sprite /home/sprite/detent 2>/dev/null || true

export ORIG_PATH="$HOME/.local/bin:/usr/local/bin:$PATH"
exec sudo --preserve-env=ORIG_PATH,DETENT_BRANCH,DETENT_SHA,DETENT_MODE unshare -m bash -c '
  set -euo pipefail
  umount /proc/sys/kernel/random/boot_id 2>/dev/null || true
  mount --bind /mnt/cgroup2 /sys/fs/cgroup
  if [ -S /.sprite/api.sock ]; then
    mount --bind /dev/null /.sprite/api.sock
  fi
  echo $$ > /sys/fs/cgroup/sprite-system/detent-release-ci/detent-runner/cgroup.procs
  exec setpriv --reuid=sprite --regid=sprite --init-groups env HOME=/home/sprite USER=sprite LOGNAME=sprite bash -s <<'\''INNER'\''
set -euo pipefail
umask 0022
export PATH="/usr/local/go/bin:/usr/lib/postgresql/17/bin:$ORIG_PATH"
export PLAYWRIGHT_BROWSERS_PATH=/tmp/detent-cache/ms-playwright
export GOMODCACHE=/tmp/detent-cache/gomod
export GOCACHE=/tmp/detent-cache/go-build
export GOLANGCI_LINT_CACHE=/tmp/detent-cache/golangci-lint
export DETENT_TOOLS_CACHE=/tmp/detent-cache/tools
export XDG_CACHE_HOME=/tmp/detent-cache/xdg
rm -rf /home/sprite/detent/tmp/fanout.* /mnt/ci-tmp/detent-fanout.* 2>/dev/null || true
mkdir -p -m 700 "$GOMODCACHE" "$GOCACHE" "$GOLANGCI_LINT_CACHE" "$DETENT_TOOLS_CACHE" "$XDG_CACHE_HOME" "$PLAYWRIGHT_BROWSERS_PATH" /home/sprite/detent/tmp
if command -v ci-cache >/dev/null 2>&1; then
  cache_pids=()
  ci-cache pull shared/gomod.tar.zst "$GOMODCACHE" & cache_pids+=($!)
  ci-cache pull detent/tools.tar.zst "$DETENT_TOOLS_CACHE" & cache_pids+=($!)
  ci-cache pull detent/go-build.tar.zst "$GOCACHE" & cache_pids+=($!)
  if [ "$DETENT_MODE" = "lint-build" ]; then
    ci-cache pull detent/golangci-lint.tar.zst "$GOLANGCI_LINT_CACHE" & cache_pids+=($!)
  fi
  if [ "$DETENT_MODE" = "app-browser" ]; then
    ci-cache pull shared/ms-playwright.tar.zst "$PLAYWRIGHT_BROWSERS_PATH" & cache_pids+=($!)
  fi
  for cp in "${cache_pids[@]}"; do wait "$cp" || true; done
fi
cd /home/sprite/detent
git gc --auto --quiet || true
git fetch origin "+refs/heads/$DETENT_BRANCH:refs/remotes/origin/$DETENT_BRANCH"
out=$(mktemp -d /mnt/ci-tmp/detent-fanout.XXXXXX)
chmod 700 "$out"
wt="$out/source"
export TMPDIR="$out/tmp"
mkdir -p -m 700 "$TMPDIR"
cleanup() {
  git -C /home/sprite/detent worktree remove --force "$wt" >/dev/null 2>&1 || true
  rm -rf "$out"
  chmod -R u+w /tmp/detent-cache 2>/dev/null || true
  rm -rf /tmp/detent-cache 2>/dev/null || true
}
trap cleanup EXIT
git worktree add --detach "$wt" "$DETENT_SHA"
cd "$wt"
case "$DETENT_MODE" in
  lint-build)
    make build TEST_PROCS=12
    DETENT_ONLY_STEPS=assets,generated,migrations,build,vet,lint,windows-build-amd64,windows-build-arm64,windows-vet make check-release TEST_PROCS=12 ASSETS_PREPARED=true
    DETENT_HUBSERVER_SHARD=1/3 TEST_PARALLEL=12 HUBSERVER_TEST_TIMEOUT=5m bash scripts/check-release.sh 12 hubserver-shard
    if command -v ci-cache >/dev/null 2>&1; then
      ci-cache push shared/gomod.tar.zst "$GOMODCACHE" 4096 || true
      ci-cache push detent/tools.tar.zst "$DETENT_TOOLS_CACHE" 1024 || true
      ci-cache push detent/golangci-lint.tar.zst "$GOLANGCI_LINT_CACHE" 2048 || true
      ci-cache push detent/go-build.tar.zst "$GOCACHE" 3072 || true
    fi
    ;;
  app-browser)
    make assets
    DETENT_ONLY_STEPS=assets,app,browser,subprocess-lifecycle make check-release TEST_PROCS=12 ASSETS_PREPARED=true
    DETENT_HUBSERVER_SHARD=2/3 TEST_PARALLEL=12 HUBSERVER_TEST_TIMEOUT=5m bash scripts/check-release.sh 12 hubserver-shard
    ;;
  race-1)
    DETENT_RACE_SHARD=1/2 TEST_PARALLEL=4 RACE_TEST_TIMEOUT=14m bash scripts/check-release.sh 8 race
    DETENT_HUBSERVER_SHARD=3/3 TEST_PARALLEL=12 HUBSERVER_TEST_TIMEOUT=5m bash scripts/check-release.sh 12 hubserver-shard
    ;;
  race-2)
    DETENT_RACE_SHARD=2/2 TEST_PARALLEL=4 RACE_TEST_TIMEOUT=14m bash scripts/check-release.sh 8 race
    ;;
  full-1)
    DETENT_FULL_EXCLUDE_HUBSERVER=true DETENT_FULL_EXCLUDE_WORKSPACE=true DETENT_FULL_SHARD=1/2 TEST_PARALLEL=2 TEST_TIMEOUT=14m bash scripts/check-release.sh 4 full
    python3 -c "b = bytes([1]) * (6 * 1024 * 1024 * 1024); del b" 2>/dev/null || true
    (while sleep 15; do python3 -c "b = bytes([1]) * (4 * 1024 * 1024 * 1024); del b" 2>/dev/null || true; done) &
    keep_pid=$!
    trap "kill $keep_pid 2>/dev/null || true; cleanup" EXIT
    env -u DETENT_API_TOKEN DETENT_TEST_POSTGRES=binary go test -p 1 -parallel 1 -timeout=5m ./internal/workspace/validationcmd ./internal/workspace/landing ./internal/workspace
    kill "$keep_pid" 2>/dev/null || true
    ;;
  full-2)
    DETENT_FULL_EXCLUDE_HUBSERVER=true DETENT_FULL_EXCLUDE_WORKSPACE=true DETENT_FULL_SHARD=2/2 TEST_PARALLEL=2 TEST_TIMEOUT=14m bash scripts/check-release.sh 4 full
    python3 -c "b = bytes([1]) * (6 * 1024 * 1024 * 1024); del b" 2>/dev/null || true
    (while sleep 15; do python3 -c "b = bytes([1]) * (4 * 1024 * 1024 * 1024); del b" 2>/dev/null || true; done) &
    keep_pid=$!
    trap "kill $keep_pid 2>/dev/null || true; cleanup" EXIT
    env -u DETENT_API_TOKEN DETENT_TEST_POSTGRES=binary go test -p 1 -parallel 1 -timeout=6m ./internal/cli
    kill "$keep_pid" 2>/dev/null || true
    ;;
esac
if [ "$(git rev-parse HEAD)" != "$DETENT_SHA" ] || [ -n "$(git status --porcelain)" ]; then
  echo "Validation modified checkout at $DETENT_SHA" >&2
  exit 1
fi
INNER
'
EOF
)
  fly sprites exec -o "$org" -s "$sprite" -- env DETENT_BRANCH="$branch" DETENT_SHA="$sha" DETENT_MODE="$mode" bash -lc "$remote_cmd" > "$log_file" 2>&1
}

started=$SECONDS
pids=()
logs=()
skipped=()
skipped_count=0
for idx in "${!sprites[@]}"; do
  lane_ctx="sprite-ci/${modes[$idx]}"
  log_file="$log_dir/${modes[$idx]}.log"
  logs+=("$log_file")
  if printf '%s\n' "$passed_lanes" | grep -Fxq "$lane_ctx"; then
    skipped+=(1)
    skipped_count=$((skipped_count + 1))
    pids+=("")
    : > "$log_file"
  else
    skipped+=(0)
    run_on_sprite "${sprites[$idx]}" "${modes[$idx]}" "$log_file" &
    pids+=($!)
  fi
done

failed=0
summary=()
for idx in "${!sprites[@]}"; do
  lane_ctx="sprite-ci/${modes[$idx]}"
  if [ "${skipped[$idx]}" -eq 1 ]; then
    echo "[${sprites[$idx]} ${modes[$idx]}] skipped (already green on $sha)"
    continue
  fi
  rc=0
  wait "${pids[$idx]}" || rc=$?
  lane_elapsed=$((SECONDS - started))
  echo "[${sprites[$idx]} ${modes[$idx]}] exit=$rc elapsed=${lane_elapsed}s (log: ${logs[$idx]})"
  if [ "$rc" -eq 0 ]; then
    gh api -X POST "repos/$repository/statuses/$sha" -f context="$lane_ctx" -f state=success -f description="Passed on ${sprites[$idx]} in ${lane_elapsed}s" >/dev/null || true
  else
    gh api -X POST "repos/$repository/statuses/$sha" -f context="$lane_ctx" -f state=failure -f description="Failed on ${sprites[$idx]} (exit=$rc) after ${lane_elapsed}s" >/dev/null || true
    failed=1
    summary+=("${modes[$idx]}=$rc")
  fi
done

elapsed=$((SECONDS - started))
minutes=$(((elapsed + 59) / 60))
state=success
description="Sprite 9-way fan-out on $org in ${minutes}m (${elapsed}s)"
platform_description="Linux Sprites success, Windows cross-build/vet success on $org in ${minutes}m"
if [ "$failed" -ne 0 ]; then
  state=failure
  description="Sprite 9-way fan-out failed after ${minutes}m (${summary[*]})"
  platform_description="Linux Sprites failure after ${minutes}m (${summary[*]})"
fi
gh api -X POST "repos/$repository/statuses/$sha" -f context="$context" -f state="$state" -f description="${description:0:140}" >/dev/null
if [ "$state" = failure ] || [ "$platform_fresh" -eq 0 ] || [ "$skipped_count" -eq 0 ]; then
  gh api -X POST "repos/$repository/statuses/$sha" -f context=platform-full-ci -f state="$state" -f description="${platform_description:0:140}" >/dev/null
  echo "Posted $context=$state and platform-full-ci=$state on $sha in ${minutes}m (${elapsed}s). Logs: $log_dir"
else
  echo "Posted $context=$state (preserved existing platform-full-ci) on $sha in ${minutes}m (${elapsed}s). Logs: $log_dir"
fi

if [ "$state" = failure ]; then
  for idx in "${!logs[@]}"; do
    f="${logs[$idx]}"
    if grep -qE '^--- FAIL|^FAIL[[:space:]]|Finished .*: exit=[1-9]' "$f" 2>/dev/null; then
      echo "=== tail $f ===" >&2
      grep -E '^--- FAIL|^FAIL[[:space:]]|Finished .*: exit=[1-9]' "$f" | tail -15 >&2 || true
    fi
  done
  exit 1
fi

if [ "$branch" != develop ]; then
  gh workflow run release-finalize.yml --repo "$repository" --ref "$branch"
  echo "Dispatched release-finalize.yml on $branch; it tags only when every required status is green on $sha."
fi
