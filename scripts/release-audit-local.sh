#!/usr/bin/env bash
set -euo pipefail

branch="${1:-}"
if [ "$#" -ne 1 ] || [[ ! "$branch" =~ ^release/v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$ ]]; then
  echo "Usage: scripts/release-audit-local.sh release/vX.Y" >&2
  exit 1
fi
script_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd -P)"
root="$(git -C "$script_dir" rev-parse --show-toplevel)"
cd "$root"
git fetch --tags origin "+refs/heads/$branch:refs/remotes/origin/$branch" '+refs/heads/release/v*:refs/remotes/origin/release/v*'
sha="$(git rev-parse --verify "refs/remotes/origin/$branch^{commit}")"
previous="$(git for-each-ref --format='%(refname:strip=3)' refs/remotes/origin/release/ | jq -Rrs --arg branch "$branch" '
  def version: capture("^release/v(?<major>0|[1-9][0-9]*)\\.(?<minor>0|[1-9][0-9]*)$") | [.major, .minor] | map(tonumber);
  ($branch | version) as $current
  | [split("\n")[] | select(test("^release/v(0|[1-9][0-9]*)\\.(0|[1-9][0-9]*)$"))
     | {branch: ., version: version} | select(.version < $current)]
  | sort_by(.version) | last | .branch // empty
')"
if [ -z "$previous" ]; then
  echo "No previous release series branch exists below $branch; cannot select an audit base." >&2
  exit 1
fi
base="$(git merge-base "refs/remotes/origin/$previous" "$sha")"
repository="$(gh repo view --json nameWithOwner --jq .nameWithOwner)"
scope=full
creators="${DETENT_RELEASE_STATUS_CREATORS_JSON:-$(gh variable get DETENT_RELEASE_STATUS_CREATORS_JSON --repo "$repository" 2>/dev/null || true)}"
if [ -n "${DETENT_AUDIT_BASE:-}" ]; then
  override="$(git rev-parse --verify "${DETENT_AUDIT_BASE}^{commit}")"
  if ! git merge-base --is-ancestor "$base" "$override" || ! git merge-base --is-ancestor "$override" "$sha" || [ "$override" = "$sha" ]; then
    echo "DETENT_AUDIT_BASE must be a strict ancestor of $branch inside the series." >&2
    exit 1
  fi
  if ! gh api "repos/$repository/commits/$override/statuses?per_page=100" |
    jq -e --argjson creators "${creators:-[]}" 'any(.[]; .context == "release-security-audit" and (.creator.login as $login | $creators | index($login)) != null)' > /dev/null; then
    echo "DETENT_AUDIT_BASE $override has no release-security-audit status from an allowlisted creator." >&2
    exit 1
  fi
  base="$override"
  scope=delta
elif [ -n "$creators" ] && [ "$sha" != "$base" ]; then
  for candidate in $(git rev-list --first-parent --max-count=100 "$sha^" "^$base"); do
    if gh api "repos/$repository/commits/$candidate/statuses?per_page=100" |
      jq -e --argjson creators "$creators" 'any(.[]; .context == "release-security-audit" and (.creator.login as $login | $creators | index($login)) != null)' > /dev/null; then
      base="$candidate"
      scope=delta
      break
    fi
  done
fi
filed=""
if [ "$scope" = delta ]; then
  base_state="$(gh api "repos/$repository/commits/$base/statuses?per_page=100" |
    jq -r --argjson creators "${creators:-[]}" '[.[] | select(.context == "release-security-audit" and (.creator.login as $login | $creators | index($login)) != null)] | max_by(.id) | .state')"
  if [ "$base_state" != success ]; then
    filed="${DETENT_AUDIT_FILED:-}"
    if [[ ! "$filed" =~ ^#?[0-9]+(,#?[0-9]+)*$ ]]; then
      echo "The audit base ${base:0:7} failed its audit; set DETENT_AUDIT_FILED to the issues that track its unresolved findings (for example #1939,#1959)." >&2
      exit 1
    fi
  fi
fi
echo "Audit scope: $scope ${base:0:7}..${sha:0:7}${filed:+; base findings filed in $filed}"
backend="${DETENT_AUDIT_BACKEND:-claude}"
mkdir -p "$root/tmp"
output_dir="$(mktemp -d "$root/tmp/release-audit.XXXXXX")"
worktree="$output_dir/source"
last_message="$output_dir/last-message.json"
findings="$output_dir/findings.json"
cleanup() {
  git worktree remove --force "$worktree"
}
trap cleanup EXIT
git worktree add --detach "$worktree" "$sha"
prompt="$(cat "$script_dir/release-audit-prompt.md")"
prompt="${prompt//\{BASE\}/$base}"
prompt="${prompt//\{HEAD\}/$sha}"
echo "Audit backend: $backend"
echo "Audit findings: $findings"
case "$backend" in
  claude)
    model="${DETENT_AUDIT_MODEL:-opus}"
    events="$output_dir/claude-result.json"
    schema='{"type":"object","additionalProperties":false,"required":["verdict","findings"],"properties":{"verdict":{"type":"string","enum":["pass","fail"]},"findings":{"type":"array","items":{"type":"object","additionalProperties":false,"required":["file","line","severity","summary"],"properties":{"file":{"type":"string","minLength":1},"line":{"type":"integer","minimum":1},"severity":{"type":"string","enum":["p1","p2","p3"]},"summary":{"type":"string","minLength":1}}}}}}'
    echo "Audit output: $output_dir/claude.log"
    echo "Audit result: $events"
    if ! (cd "$worktree" && claude -p --model "$model" --effort max --permission-mode dontAsk --allowedTools "Read,Grep,Glob,Bash(git:*),Bash(rg:*),Bash(sed:*),Bash(awk:*),Bash(wc:*),Bash(ls:*),Bash(head:*),Bash(tail:*),Bash(find:*)" --disallowedTools "Edit,Write,NotebookEdit" --output-format json --json-schema "$schema" "$prompt" < /dev/null > "$events" 2> "$output_dir/claude.log"); then
      echo "Claude failed; no audit status posted. See $output_dir/claude.log" >&2
      exit 1
    fi
    if ! jq -er '
      if type != "object" or .type != "result" or .subtype != "success" or (.is_error == true) then
        error("failed audit")
      elif (.structured_output | type) == "object" then
        .structured_output
      else
        error("missing structured_output")
      end
    ' "$events" > "$last_message"; then
      echo "Invalid Claude audit result; no audit status posted. See $events" >&2
      exit 1
    fi
    ;;
  codex)
    model="${DETENT_AUDIT_MODEL:-gpt-6.1-terra}"
    events="$output_dir/codex-events.jsonl"
    echo "Audit output: $output_dir/codex.log"
    echo "Audit events: $events"
    if ! codex exec -m "$model" -c model_reasoning_effort="max" --sandbox read-only -C "$worktree" --json -o "$output_dir/codex-last-message.json" "$prompt" < /dev/null > "$events" 2> "$output_dir/codex.log"; then
      echo "Codex failed; no audit status posted. See $output_dir/codex.log" >&2
      exit 1
    fi
    if ! jq -ner '
      reduce inputs as $event (
        {started: false, completed: false, message: null};
        if ($event | type) != "object" then error("invalid event")
        elif $event.type == "turn.started" then
          if .started then error("multiple turns") else .started = true end
        elif $event.type == "turn.failed" or $event.type == "error" then error("failed audit")
        elif $event.type == "turn.completed" then
          if .started and (.completed | not) then .completed = true else error("unexpected completion") end
        elif $event.type == "item.completed" and $event.item.type == "agent_message" then
          if (.started | not) or .completed or ($event.item.text | type) != "string" then error("invalid agent message")
          elif ($event.item.text | test("\\S")) then .message = $event.item.text
          else . end
        else . end
      )
      | if .completed and .message != null then .message else error("missing completed audit message") end
    ' "$events" > "$last_message"; then
      echo "Invalid audit event stream; no audit status posted. See $events" >&2
      exit 1
    fi
    ;;
  *)
    echo "Unsupported DETENT_AUDIT_BACKEND=$backend (expected claude or codex)." >&2
    exit 1
    ;;
esac
if ! jq -se '
  length == 1 and (.[0] |
    type == "object" and (keys == ["findings", "verdict"]) and
    (.verdict == "pass" or .verdict == "fail") and
    (.findings | type == "array") and
    all(.findings[];
      type == "object" and (keys == ["file", "line", "severity", "summary"]) and
      (.severity == "p1" or .severity == "p2" or .severity == "p3") and
      (.file | type == "string" and length > 0) and
      (.line | type == "number" and . >= 1 and floor == .) and
      (.summary | type == "string" and length > 0)) and
    ((.verdict == "fail") == any(.findings[]; .severity == "p1" or .severity == "p2")))
' "$last_message" > /dev/null; then
  echo "Invalid audit verdict; no audit status posted. See $last_message" >&2
  exit 1
fi
jq . "$last_message" > "$findings"
count="$(jq '[.findings[] | select(.severity == "p1" or .severity == "p2")] | length' "$findings")"
state=success
description="No P1/P2 findings in $scope audit ${base:0:7}..${sha:0:7}${filed:+; base findings filed in $filed}"
if [ "$count" -gt 0 ]; then
  state=failure
  description="$count P1/P2 findings in $scope audit ${base:0:7}..${sha:0:7}"
fi
gh api -X POST "repos/$repository/statuses/$sha" -f context=release-security-audit -f state="$state" -f description="$description" > /dev/null
echo "Posted release-security-audit=$state on $sha."
if [ "$state" = failure ]; then
  exit 1
fi
if ! gh api --paginate --slurp "repos/$repository/commits/$sha/status?per_page=100" |
  jq -e --arg sha "$sha" '
    all(.[]; .sha == $sha) and
    ([.[].statuses[] | select(.context == "scheduled-full-ci")] | max_by(.id) |
      .state == "success" and (.id | type == "number") and .id > 0)
  ' > /dev/null; then
  echo "Waiting for local validation: no current scheduled-full-ci success on $sha; run scripts/release-validate-local.sh $branch."
  exit 0
fi
gh workflow run release-finalize.yml --repo "$repository" --ref "$branch"
echo "Dispatched release-finalize.yml on $branch."
