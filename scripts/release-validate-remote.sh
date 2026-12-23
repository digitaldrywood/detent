#!/usr/bin/env bash
set -euo pipefail

branch="${1:-}"
if [ "$#" -ne 1 ] || { [ "$branch" != develop ] && [[ ! "$branch" =~ ^release/v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$ ]]; }; then
  echo "Usage: scripts/release-validate-remote.sh develop|release/vX.Y" >&2
  exit 1
fi

env_host="${DETENT_VALIDATE_HOST:-}"
env_repo="${DETENT_VALIDATE_REPO:-}"
env_concurrency="${DETENT_VALIDATE_CONCURRENCY:-}"

config_file="${XDG_CONFIG_HOME:-$HOME/.config}/detent/release-validate.env"
if [ -f "$config_file" ]; then
  # shellcheck source=/dev/null
  . "$config_file"
fi

host="${env_host:-${DETENT_VALIDATE_HOST:-}}"
remote_repo="${env_repo:-${DETENT_VALIDATE_REPO:-}}"
concurrency="${env_concurrency:-${DETENT_VALIDATE_CONCURRENCY:-4}}"

if [ -z "$host" ] || [ -z "$remote_repo" ]; then
  cat >&2 <<'EOF'
Missing remote validation configuration: DETENT_VALIDATE_HOST and DETENT_VALIDATE_REPO must be set.
Export them in the environment or define them in ~/.config/detent/release-validate.env, for example:
  DETENT_VALIDATE_HOST=example-host
  DETENT_VALIDATE_REPO='$HOME/projects/owner/repository'
  DETENT_VALIDATE_CONCURRENCY=3
EOF
  exit 1
fi
modes=(
  "app-browser"
  "full-2"
  "full-1"
  "lint-build"
  "race"
)

script_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd -P)"
root="$(cd "$script_dir/.." && git rev-parse --show-toplevel)"
cd "$root"

git fetch origin "+refs/heads/$branch:refs/remotes/origin/$branch"
sha="$(git rev-parse --verify "refs/remotes/origin/$branch^{commit}")"
repository="$(gh repo view --json nameWithOwner --jq .nameWithOwner)"
context=scheduled-full-ci
if [ "$branch" = develop ]; then context=develop-full-ci; fi

# Fast local gofmt preflight on recently changed Go files so trivial formatting errors fail in <1s.
if command -v gofmt >/dev/null 2>&1; then
  preflight_files="$(git diff --name-only --diff-filter=ACM "${sha}~20..${sha}" -- '*.go' 2>/dev/null || true)"
  if [ -n "$preflight_files" ]; then
    unformatted=""
    while IFS= read -r f; do
      [ -n "$f" ] || continue
      if ! diff -q <(git show "${sha}:${f}") <(git show "${sha}:${f}" | gofmt) >/dev/null 2>&1; then
        unformatted="${unformatted}  ${f}\n"
      fi
    done <<< "$preflight_files"
    if [ -n "$unformatted" ]; then
      printf 'Local gofmt preflight failed on %s:\n%bRun gofmt before burning a remote CI pass.\n' "$sha" "$unformatted" >&2
      exit 1
    fi
  fi
fi

log_dir="$(mktemp -d "${TMPDIR:-/tmp}/detent-remote-validate.XXXXXX")"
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

# Path-aware ancestor carryover for app-browser: if a recent ancestor (<=5 commits) has a fresh
# green sprite-ci/app-browser and only non-hubserver/non-cli Go *_test.go or docs files changed,
# carry over app-browser without rerunning Playwright/Vitest (~12m saved on test fixes).
if [ "$platform_fresh" -eq 1 ] && ! printf '%s\n' "$passed_lanes" | grep -Fxq "sprite-ci/app-browser"; then
  for anc in $(git rev-list --skip=1 --max-count=5 "$sha"); do
    changed="$(git diff --name-only "$anc..$sha" 2>/dev/null || true)"
    [ -n "$changed" ] || continue
    safe=1
    while IFS= read -r f; do
      [ -n "$f" ] || continue
      case "$f" in
        internal/hubserver/*|internal/cli/*)
          safe=0; break ;;
        *_test.go|docs/*|scripts/release-validate-*.sh)
          ;;
        *)
          safe=0; break ;;
      esac
    done <<< "$changed"
    if [ "$safe" -eq 1 ]; then
      anc_json="$(gh api "repos/$repository/commits/$anc/status" 2>/dev/null || true)"
      if [ -n "$anc_json" ] && jq -e --argjson now "$now" '
        any((.statuses // [])[];
          .context == "sprite-ci/app-browser"
          and .state == "success"
          and ((.created_at | strings | fromdateiso8601?) as $ts
               | $ts != null and $ts <= $now and $ts >= ($now - 86400)))
      ' <<< "$anc_json" >/dev/null 2>&1; then
        gh api -X POST "repos/$repository/statuses/$sha" -f context="sprite-ci/app-browser" -f state=success -f description="Carried over from green ancestor ${anc:0:9} (no app/browser/hubserver/cli changes)" >/dev/null || true
        passed_lanes="$(printf '%s\nsprite-ci/app-browser\n' "$passed_lanes")"
        break
      fi
    fi
  done
fi

echo "Validating $branch @ $sha on $host (6 lanes, concurrency=$concurrency, full CPU/IO priority, \$0 Fly cost):"
for mode in "${modes[@]}"; do
  lane_ctx="sprite-ci/$mode"
  if printf '%s\n' "$passed_lanes" | grep -Fxq "$lane_ctx"; then
    echo "  $mode (SKIP: already green on $sha)"
  else
    echo "  $mode"
  fi
done
echo "Logs: $log_dir"

gh api -X POST "repos/$repository/statuses/$sha" -f context="$context" -f state=pending -f description="Remote Linux validation running" >/dev/null

# Acquire an exclusive host-wide validation lock over a persistent SSH session so
# concurrent runs never oversubscribe CPU or exhaust the 16 GiB /mnt/ci-tmp tmpfs.
# Because flock is bound to the remote SSH process lifetime, abrupt disconnects
# release the lock automatically.
lock_fifo="$(mktemp -u "${log_dir}/lock.fifo.XXXXXX")"
mkfifo "$lock_fifo"
exec 3<>"$lock_fifo"
rm -f "$lock_fifo"
lock_ready="${log_dir}/lock.ready"
ssh -o ServerAliveInterval=30 -o ServerAliveCountMax=3 "$host" bash -s -- "$branch" "$sha" <<'LOCK' <&3 > "$lock_ready" 2>&1 &
  set -euo pipefail
  mkdir -p -m 700 "$HOME/.cache/detent-validate"
  exec 9>"$HOME/.cache/detent-validate/validate-run.lock"
  if ! flock -n 9; then
    echo "LOCK_WAITING"
    flock 9
  fi
  printf '%s %s %s\n' "$$" "$1" "$2" >&9
  if [ -d /mnt/ci-tmp/detent-validate/run ]; then
    rm -rf /mnt/ci-tmp/detent-validate/run/* 2>/dev/null || true
  fi
  echo "LOCK_ACQUIRED"
  cat >/dev/null || true
LOCK
lock_ssh_pid=$!
release_remote_lock() {
  exec 3>&- 2>/dev/null || true
  if [ -n "${lock_ssh_pid:-}" ] && kill -0 "$lock_ssh_pid" 2>/dev/null; then
    kill "$lock_ssh_pid" 2>/dev/null || true
    wait "$lock_ssh_pid" 2>/dev/null || true
  fi
}
trap release_remote_lock EXIT

waited_msg=0
while ! grep -Fxq "LOCK_ACQUIRED" "$lock_ready" 2>/dev/null; do
  if ! kill -0 "$lock_ssh_pid" 2>/dev/null; then
    echo "Failed to acquire remote validation lock on $host:" >&2
    cat "$lock_ready" >&2
    exit 1
  fi
  if [ "$waited_msg" -eq 0 ] && grep -Fxq "LOCK_WAITING" "$lock_ready" 2>/dev/null; then
    echo "Waiting for active validation run on $host to finish..."
    waited_msg=1
  fi
  sleep 1
done

# Fetch once on the remote host before running lanes so git refs never race.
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
    export GOCACHE="$HOME/.cache/detent-validate/go-build-${DETENT_MODE}"
    export GOLANGCI_LINT_CACHE="$HOME/.cache/detent-validate/golangci-lint"
    export DETENT_TOOLS_CACHE="$HOME/.cache/detent-validate/tools"
    if [ -d /mnt/ci-tmp ] && [ -w /mnt/ci-tmp ]; then
      run_root="/mnt/ci-tmp/detent-validate/run"
      full_procs=3
    else
      run_root="$HOME/.cache/detent-validate/run"
      full_procs=2
    fi
    mkdir -p -m 700 "$GOCACHE" "$GOLANGCI_LINT_CACHE" "$DETENT_TOOLS_CACHE" "$run_root"
    repo_dir="$(eval echo "$DETENT_REPO")"
    out="$(mktemp -d "${run_root}/${DETENT_MODE}.XXXXXX")"
    chmod 700 "$out"
    wt="$out/source"
    export TMPDIR="$out/tmp"
    mkdir -p -m 700 "$TMPDIR"
    lock_file="${repo_dir}/.git/detent-remote-worktree.lock"
    cleanup() {
      flock "$lock_file" git -C "$repo_dir" worktree remove --force "$wt" >/dev/null 2>&1 || true
      rm -rf "$out"
    }
    trap cleanup EXIT
    flock "$lock_file" git -C "$repo_dir" worktree add --detach "$wt" "$DETENT_SHA" >/dev/null

    systemd-run --user --scope -p Delegate=yes bash -s -- "$wt" "$DETENT_MODE" "$DETENT_SHA" "$full_procs" <<'INNER'
      set -euo pipefail
      wt="$1"
      DETENT_MODE="$2"
      DETENT_SHA="$3"
      full_procs="$4"
      cg_rel="$(awk -F: '/^0::/{print $3}' /proc/self/cgroup)"
      cg_dir="/sys/fs/cgroup${cg_rel}"
      mkdir -p "${cg_dir}/detent-runner"
      echo $$ > "${cg_dir}/detent-runner/cgroup.procs"
      echo "+memory +pids" > "${cg_dir}/cgroup.subtree_control"
      cd "$wt"
      case "$DETENT_MODE" in
        lint-build)
          make assets
          DETENT_ONLY_STEPS=assets,generated,migrations,build,vet,lint,windows-build-amd64,windows-build-arm64,windows-vet make check-release TEST_PROCS=6 ASSETS_PREPARED=true
          ;;
        app-browser)
          make assets
          DETENT_ONLY_STEPS=assets,app,browser,subprocess-lifecycle make check-release TEST_PROCS=8 ASSETS_PREPARED=true
          ;;
        race)
          TEST_PARALLEL=4 RACE_TEST_TIMEOUT=10m bash scripts/check-release.sh 6 race
          DETENT_HUBSERVER_SHARD=1/2 TEST_PARALLEL=4 HUBSERVER_TEST_TIMEOUT=8m bash scripts/check-release.sh 4 hubserver-shard
          ;;
        full-2)
          DETENT_FULL_SKIP_RACE_COVERED=true DETENT_FULL_EXCLUDE_HUBSERVER=true DETENT_FULL_EXCLUDE_WORKSPACE=true DETENT_FULL_SHARD=2/2 TEST_PARALLEL=2 TEST_TIMEOUT=14m bash scripts/check-release.sh "$full_procs" full
          env -u DETENT_API_TOKEN GIT_TERMINAL_PROMPT=0 DETENT_TEST_POSTGRES=binary go test -p 1 -parallel 4 -timeout=5m ./internal/cli
          ;;
        full-1)
          DETENT_FULL_SKIP_RACE_COVERED=true DETENT_FULL_EXCLUDE_HUBSERVER=true DETENT_FULL_EXCLUDE_WORKSPACE=true DETENT_FULL_SHARD=1/2 TEST_PARALLEL=2 TEST_TIMEOUT=14m bash scripts/check-release.sh "$full_procs" full
          DETENT_HUBSERVER_SHARD=2/2 TEST_PARALLEL=4 HUBSERVER_TEST_TIMEOUT=8m bash scripts/check-release.sh 4 hubserver-shard
          env -u DETENT_API_TOKEN DETENT_TEST_POSTGRES=binary go test -p 3 -parallel 4 -timeout=5m ./internal/workspace/validationcmd ./internal/workspace/landing ./internal/workspace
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
pending_modes=()

for mode in "${modes[@]}"; do
  lane_ctx="sprite-ci/$mode"
  if printf '%s\n' "$passed_lanes" | grep -Fxq "$lane_ctx"; then
    echo "[$host $mode] skipped (already green on $sha)"
    skipped_count=$((skipped_count + 1))
  else
    pending_modes+=("$mode")
  fi
done

active_pids=()
active_modes=()

reap_finished() {
  local new_pids=() new_modes=() i pid mode rc lane_elapsed lane_ctx log_file
  for i in "${!active_pids[@]}"; do
    pid="${active_pids[$i]}"
    mode="${active_modes[$i]}"
    if ! kill -0 "$pid" 2>/dev/null; then
      rc=0
      wait "$pid" || rc=$?
      lane_elapsed=$((SECONDS - started))
      lane_ctx="sprite-ci/$mode"
      log_file="$log_dir/$mode.log"
      echo "[$host $mode] exit=$rc elapsed=${lane_elapsed}s (log: $log_file)"
      if [ "$rc" -eq 0 ]; then
        gh api -X POST "repos/$repository/statuses/$sha" -f context="$lane_ctx" -f state=success -f description="Passed on $host in ${lane_elapsed}s" >/dev/null || true
      else
        gh api -X POST "repos/$repository/statuses/$sha" -f context="$lane_ctx" -f state=failure -f description="Failed on $host (exit=$rc) after ${lane_elapsed}s" >/dev/null || true
        failed=1
        summary+=("$mode=$rc")
      fi
    else
      new_pids+=("$pid")
      new_modes+=("$mode")
    fi
  done
  active_pids=("${new_pids[@]+"${new_pids[@]}"}")
  active_modes=("${new_modes[@]+"${new_modes[@]}"}")
}

for mode in "${pending_modes[@]+"${pending_modes[@]}"}"; do
  while [ "${#active_pids[@]}" -ge "$concurrency" ]; do
    sleep 1
    reap_finished
  done
  log_file="$log_dir/$mode.log"
  run_lane "$mode" "$log_file" &
  active_pids+=("$!")
  active_modes+=("$mode")
done

while [ "${#active_pids[@]}" -gt 0 ]; do
  sleep 1
  reap_finished
done

elapsed=$((SECONDS - started))
minutes=$(((elapsed + 59) / 60))
state=success
description="Remote Linux validation in ${minutes}m (${elapsed}s)"
platform_description="Remote Linux success, Windows cross-build/vet success in ${minutes}m"
if [ "$failed" -ne 0 ]; then
  state=failure
  description="Remote Linux validation failed after ${minutes}m (${summary[*]})"
  platform_description="Remote Linux failure after ${minutes}m (${summary[*]})"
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
