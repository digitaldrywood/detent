# Cross-model work and review

[Back to README](../README.md#documentation)

Detent lets you assign one backend and model to implementation (`code`, `rework`, `merge`) and a different backend and model to review (`review`, `validator`, `security_audit`). You do not need to install or configure an external MCP server.

## How it works

Setting a non-blank `backend` or `model` on `stages.review` in Hub model selection enables cross-model review in two places (the seeded empty `review` stage alone does not):

1. **In-session review (`request_review`)**: During an implementation turn (`Todo`, `In Progress`, `Rework`), Detent automatically exposes a `request_review` tool to the coding agent:
   - On **Antigravity** (`agy`) and **Claude Code** (`claude`), the runner starts an ephemeral, per-turn localhost HTTP MCP server (`127.0.0.1:0`, bearer-token authenticated, single session), injects a temporary `detent` MCP config for that turn, and tears it down when the turn finishes.
   - On **Codex**, the runner exposes the same `request_review` tool as a native app-server dynamic tool.
   - When the implementer calls `request_review`, the runner captures `git status --short` and `git diff HEAD`, copies the working tree (tracked and untracked files, excluding `.git`) into a temporary standalone snapshot directory, runs a single read-only turn on the configured `review` backend/model against that snapshot, and returns the review findings directly to the implementer so it can fix P1/P2 issues before staging.
2. **Independent post-implementation review and validation**: After the implementer stages and publishes a Change version, the runner invokes the configured `review` and `validator` backend/model directly as fresh, independent turns against the immutable candidate commit.

## Setup (3 steps)

### 1. Declare both backends in `detent.yaml`

Make sure both provider CLIs are installed and authenticated on your runner host, and declare them under `agents.backends` in your repository's `detent.yaml`:

```yaml
agents:
  backends:
    - id: antigravity
      kind: antigravity
      protocol: stream-json
      command: agy
    - id: claude
      kind: claude_code
      protocol: headless
      command: claude
      options:
        permission_mode: bypassPermissions
```

Do not put `model_selection` in `detent.yaml` or runner-local `global.yaml`; Hub model selection is authoritative.

### 2. Assign per-stage backends and models in Hub model selection

Configure the stage routing in Detent Cloud (either as an organization default or as a per-project override):

- **Cloud UI**: Open **Settings → Projects → \<project\> → Models** (or **Settings → Organization → Model selection**), enable the project override if needed, and set the **Backend**, **Model**, and **Effort ceiling** columns in the **Stages** table:
  - `code`, `rework`, `merge` → your work backend and model (for example `Antigravity` / `gemini-4-neon-medium` / `medium`).
  - `review`, `validator`, `security_audit` → your review backend and model (for example `Claude Code` / `claude-fable-5-2` / `high`).
- **MCP or HTTP API**: Read the current revision with `get_project_model_selection` (or `GET /api/v2/organizations/{org}/projects/{project}/model-selection`), then update with `update_project_model_selection` (or `PUT` to the same endpoint):

```json
{
  "expected_revision": "1",
  "idempotency_key": "cross-model-review-setup",
  "selection": {
    "enabled": true,
    "stages": {
      "code": { "backend": "antigravity", "model": "gemini-4-neon-medium", "effort": "medium", "issue_complexity": false },
      "rework": { "backend": "antigravity", "model": "gemini-4-neon-medium", "effort": "medium", "issue_complexity": false },
      "merge": { "backend": "antigravity", "model": "gemini-4-neon-medium", "effort": "medium", "issue_complexity": false },
      "review": { "backend": "claude_code", "model": "claude-fable-5-2", "effort": "high", "issue_complexity": false },
      "validator": { "backend": "claude_code", "model": "claude-fable-5-2", "effort": "high", "issue_complexity": false },
      "security_audit": { "backend": "claude_code", "model": "claude-fable-5-2", "effort": "high", "issue_complexity": false }
    }
  }
}
```

### 3. Instruct the implementer in `WORKFLOW.md`

Add a line in your repository's `WORKFLOW.md` telling implementation runs to invoke `request_review` before staging changes:

```markdown
Todo, In Progress and Rework runs write code, run targeted verification, request in-session cross-model review via `request_review` when configured, and stage changes.
```

New starter `WORKFLOW.md` files created by Detent include this guidance automatically.
