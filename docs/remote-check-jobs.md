# Remote check jobs (Sprite / compute test offload)

[Back to README](../README.md#documentation)

Detent's remote check-job architecture lets local machines drive many concurrent AI coding sessions while offloading heavy test suites, linting, and validation gates to warm remote compute or Fly Sprite runners.

## Architecture: one commit-bound check-job primitive

Local runners never invoke `sprite exec` directly. Instead, all remote test and gate execution flows through the Hub as a typed, PostgreSQL-backed **remote check job**:

1. **Submit**: The lease-holding runner pushes a commit (or, for an uncommitted inner-loop tree, a non-mutating ephemeral `git commit-tree` snapshot) to a Git ref (`refs/detent/checks/<id>` or `refs/detent/checkpoints/<id>`) and submits a check job via `POST /api/v2/organizations/{org}/projects/{project}/check-jobs`.
   - For committed SHAs (`allow_receipt_reuse: true`), the Hub immediately returns an existing passing receipt matching `(head_sha, command, runner_os, runner_arch)` (**INV-5**). Dirty snapshots never reuse or satisfy committed receipts.
2. **Claim**: A warm gate/compute runner matching `(required_os, required_arch, required_capability)` claims the job via `POST .../check-jobs/claim` (`FOR UPDATE SKIP LOCKED`), bounded by the organization's active running cap (`max_org_running`, tracked directly from Hub leases rather than flaky provider list polls).
3. **Execute on one warm checkout**: The remote runner fetches only the ~5–50 KB Git delta (`git fetch --no-tags`), runs `git checkout --detach <SHA>`, verifies `git rev-parse HEAD == head_sha`, skips dependency installs when lockfile hashes (`go.sum`, `package-lock.json`, `pnpm-lock.yaml`) are unchanged, and executes the command through `internal/procgroup` while renewing its lease.
   - If the local runner cancels or loses its item lease, `POST .../check-jobs/{job}/cancel` signals `cancelled: true` on the next renewal so the remote runner kills the process group immediately.
   - Storage/SBD recycles (`EXT4-fs`, `nbd0`, `read-only file system`, `SIGBUS`, `Storage not ready`) are classified as `failure_attribution: "instance"`, causing the Hub to automatically requeue the job for another warm Sprite up to `max_attempts`.
4. **Return to the live AI session**: When exposed via the in-session `run_remote_check` MCP tool (alongside `request_review`), source-fixable test failures return directly to the active local AI session with a bounded summary and `(runner_os, runner_arch, go_version)` metadata.

## Operational defaults for Fly Sprites

- **Warm pool**: Keep 2–3 pre-provisioned, checkpointed Sprites per project (4 vCPU / 8+ GiB RAM when available) with PostgreSQL, pinned toolchains, and `node_modules` pre-installed.
- **Local `/tmp` caches**: Point `GOTMPDIR`, `GOCACHE`, and `GOLANGCI_LINT_CACHE` at local `/tmp` (`/dev/vdb`) rather than `/dev/nbd0`, and cap Go memory (`GOMEMLIMIT`, `GOGC=30`) on zero-swap VMs.
- **Landing re-gates**: Keep final landing rebases and signed pushes on the local runner (selectable per project) so headless compute runners do not require signing keys and do not lose rebase races against fast-moving integration branches.
