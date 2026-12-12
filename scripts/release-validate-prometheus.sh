#!/usr/bin/env bash
set -euo pipefail

branch="${1:-}"
if [ "$#" -ne 1 ] || { [ "$branch" != develop ] && [[ ! "$branch" =~ ^release/v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$ ]]; }; then
  echo "Usage: scripts/release-validate-prometheus.sh develop|release/vX.Y" >&2
  exit 1
fi

host="${DETENT_PROMETHEUS_HOST:-prometheus}"
remote_repo="${DETENT_PROMETHEUS_REPO:-\$HOME/projects/digitaldrywood/detent}"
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

log_dir="$(mktemp -d "${TMPDIR:-/tmp}/detent-prometheus-validate.XXXXXX")"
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

echo "Validating $branch @ $sha on $host (6 lanes, 2-way waves, \$0 Fly cost):"
for mode in "${modes[@]}"; do
  lane_ctx="sprite-ci/$mode"
  if printf '%s\n' "$passed_lanes" | grep -Fxq "$lane_ctx"; then
    echo "  $mode (SKIP: already green on $sha)"
  else
    echo "  $mode"
  fi
done
echo "Logs: $log_dir"

gh api -X POST "repos/$repository/statuses/$sha" -f context="$context" -f state=pending -f description="Prometheus Linux validation running" >/dev/null

# Fetch once on the remote host before fanning out waves so parallel lanes never race on git refs.
ssh "$host" bash -s -- "$branch" "$remote_repo" <<'FETCH'
  set -euo pipefail
  DETENT_BRANCH="$1"
  DETENT_REPO="$2"
  repo_dir="$(eval echo "$DETENT_REPO")"
  cd "$repo_dir"
  git fetch origin "+refs/heads/$DETENT_BRANCH:refs/remotes/origin/$DETENT_BRANCH" --quiet
  git worktree prune >/dev/null 2>&1 || true
FETCH

run_lane() {
  local mode="$1" log_file="$2"
  ssh "$host" bash -s -- "$sha" "$mode" "$remote_repo" <<'REMOTE' > "$log_file" 2>&1
    set -euo pipefail
    DETENT_SHA="$1"
    DETENT_MODE="$2"
    DETENT_REPO="$3"
    umask 0022
    export TZ=UTC
    export PATH="$HOME/.local/bin:/usr/local/go/bin:/usr/lib/postgresql/17/bin:/usr/local/bin:/usr/bin:/bin"
    export PLAYWRIGHT_BROWSERS_PATH="$HOME/.cache/ms-playwright"
    export DETENT_TOOLS_CACHE="$HOME/.cache/detent-validate/tools"
    run_root="$HOME/.cache/detent-validate/run"
    mkdir -p -m 700 "$DETENT_TOOLS_CACHE" "$run_root"
    repo_dir="$(eval echo "$DETENT_REPO")"
    out="$(mktemp -d "${run_root}/${DETENT_MODE}.XXXXXX")"
    chmod 700 "$out"
    wt="$out/source"
    export TMPDIR="$out/tmp"
    mkdir -p -m 700 "$TMPDIR"
    lock_file="${repo_dir}/.git/detent-prom-worktree.lock"
    cleanup() {
      flock "$lock_file" git -C "$repo_dir" worktree remove --force "$wt" >/dev/null 2>&1 || true
      rm -rf "$out"
    }
    trap cleanup EXIT
    flock "$lock_file" git -C "$repo_dir" worktree add --detach "$wt" "$DETENT_SHA" >/dev/null

    systemd-run --user --scope -p Delegate=yes -- bash -s -- "$wt" "$DETENT_MODE" "$DETENT_SHA" <<'INNER'
      set -euo pipefail
      wt="$1"
      DETENT_MODE="$2"
      DETENT_SHA="$3"
      cg_rel="$(awk -F: '/^0::/{print $3}' /proc/self/cgroup)"
      cg_dir="/sys/fs/cgroup${cg_rel}"
      mkdir -p "${cg_dir}/detent-runner"
      echo $$ > "${cg_dir}/detent-runner/cgroup.procs"
      echo "+memory +pids" > "${cg_dir}/cgroup.subtree_control"
      cd "$wt"
      case "$DETENT_MODE" in
        lint-build)
          nice -n 10 make build TEST_PROCS=8
          DETENT_ONLY_STEPS=assets,generated,migrations,build,vet,lint,windows-build-amd64,windows-build-arm64,windows-vet nice -n 10 make check-release TEST_PROCS=8 ASSETS_PREPARED=true
          DETENT_HUBSERVER_SHARD=1/3 TEST_PARALLEL=6 HUBSERVER_TEST_TIMEOUT=5m nice -n 10 bash scripts/check-release.sh 6 hubserver-shard
          ;;
        app-browser)
          make assets
          DETENT_ONLY_STEPS=assets,app,browser,subprocess-lifecycle make check-release TEST_PROCS=6 ASSETS_PREPARED=true
          DETENT_HUBSERVER_SHARD=2/3 TEST_PARALLEL=6 HUBSERVER_TEST_TIMEOUT=5m nice -n 10 bash scripts/check-release.sh 6 hubserver-shard
          ;;
        race-1)
          DETENT_RACE_SHARD=1/2 TEST_PARALLEL=4 RACE_TEST_TIMEOUT=14m nice -n 10 bash scripts/check-release.sh 6 race
          DETENT_HUBSERVER_SHARD=3/3 TEST_PARALLEL=6 HUBSERVER_TEST_TIMEOUT=5m nice -n 10 bash scripts/check-release.sh 6 hubserver-shard
          ;;
        race-2)
          DETENT_RACE_SHARD=2/2 TEST_PARALLEL=4 RACE_TEST_TIMEOUT=14m nice -n 10 bash scripts/check-release.sh 6 race
          ;;
        full-2)
          DETENT_FULL_EXCLUDE_HUBSERVER=true DETENT_FULL_EXCLUDE_WORKSPACE=true DETENT_FULL_SHARD=2/2 TEST_PARALLEL=2 TEST_TIMEOUT=14m nice -n 10 bash scripts/check-release.sh 4 full
          env -u DETENT_API_TOKEN DETENT_TEST_POSTGRES=binary nice -n 10 go test -p 1 -parallel 1 -timeout=6m ./internal/cli
          ;;
        full-1)
          DETENT_FULL_EXCLUDE_HUBSERVER=true DETENT_FULL_EXCLUDE_WORKSPACE=true DETENT_FULL_SHARD=1/2 TEST_PARALLEL=2 TEST_TIMEOUT=14m nice -n 10 bash scripts/check-release.sh 4 full
          env -u DETENT_API_TOKEN DETENT_TEST_POSTGRES=binary nice -n 10 go test -p 1 -parallel 1 -timeout=5m ./internal/workspace/validationcmd ./internal/workspace/landing ./internal/workspace
          ;;
      esac
      if [ "$(git rev-parse HEAD)" != "$DETENT_SHA" ] || [ -n "$(git status --porcelain)" ]; then
        echo "Validation modified checkout at $DETENT_SHA" >&2
        exit 1
      fi
INNER
REMOTE
}

started=$SECONDS
failed=0
skipped_count=0
summary=()
waves=(
  "lint-build app-browser"
  "race-1 race-2"
  "full-2 full-1"
)

for wave in "${waves[@]}"; do
  wave_pids=()
  wave_modes=()
  wave_logs=()
  for mode in $wave; do
    lane_ctx="sprite-ci/$mode"
    log_file="$log_dir/$mode.log"
    if printf '%s\n' "$passed_lanes" | grep -Fxq "$lane_ctx"; then
      echo "[$host $mode] skipped (already green on $sha)"
      skipped_count=$((skipped_count + 1))
      continue
    fi
    wave_modes+=("$mode")
    wave_logs+=("$log_file")
    run_lane "$mode" "$log_file" &
    wave_pids+=($!)
  done
  for idx in "${!wave_pids[@]}"; do
    mode="${wave_modes[$idx]}"
    log_file="${wave_logs[$idx]}"
    lane_ctx="sprite-ci/$mode"
    rc=0
    wait "${wave_pids[$idx]}" || rc=$?
    lane_elapsed=$((SECONDS - started))
    echo "[$host $mode] exit=$rc elapsed=${lane_elapsed}s (log: $log_file)"
    if [ "$rc" -eq 0 ]; then
      gh api -X POST "repos/$repository/statuses/$sha" -f context="$lane_ctx" -f state=success -f description="Passed on $host in ${lane_elapsed}s" >/dev/null || true
    else
      gh api -X POST "repos/$repository/statuses/$sha" -f context="$lane_ctx" -f state=failure -f description="Failed on $host (exit=$rc) after ${lane_elapsed}s" >/dev/null || true
      failed=1
      summary+=("$mode=$rc")
    fi
  done
done

elapsed=$((SECONDS - started))
minutes=$(((elapsed + 59) / 60))
state=success
description="Prometheus Linux validation in ${minutes}m (${elapsed}s)"
platform_description="Linux Prometheus success, Windows cross-build/vet success in ${minutes}m"
if [ "$failed" -ne 0 ]; then
  state=failure
  description="Prometheus Linux validation failed after ${minutes}m (${summary[*]})"
  platform_description="Linux Prometheus failure after ${minutes}m (${summary[*]})"
fi
gh api -X POST "repos/$repository/statuses/$sha" -f context="$context" -f state="$state" -f description="${description:0:140}" >/dev/null
if [ "$state" = failure ] || [ "$platform_fresh" -eq 0 ] || [ "$skipped_count" -eq 0 ]; then
  gh api -X POST "repos/$repository/statuses/$sha" -f context=platform-full-ci -f state="$state" -f description="${platform_description:0:140}" >/dev/null
  echo "Posted $context=$state and platform-full-ci=$state on $sha in ${minutes}m (${elapsed}s). Logs: $log_dir"
else
  echo "Posted $context=$state (preserved existing platform-full-ci) on $sha in ${minutes}m (${elapsed}s). Logs: $log_dir"
fi

if [ "$state" = failure ]; then
  for f in "$log_dir"/*.log; do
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
