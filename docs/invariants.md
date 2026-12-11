# Repository invariants

These rules apply to all repository changes. Each invariant is a concept, stated in a few sentences and applied at review. Identify affected INV IDs in the Change description; put per-change rationale, evidence and verification there or in issue comments, as required by INV-16.

An invariant is a rule, not a specification and not a test. Invariants are enforced by review, human or AI, and by nothing else. Never write a test, source scanner, baseline file, lint rule or gate step to enforce an invariant, and never name a test in this document. Tests cover the behavior of code; they do not police rules. Only a change to a rule edits this document.

INV numbers are permanent identifiers. A retired invariant keeps its number as
a retired entry; numbers are never reused or renumbered.

## INV-1 — Lane ownership

The Hub is the source of truth for an item’s lane and grants one fenced, renewable lease per item across its phases. The runner holding that lease moves the item through its lanes as phases complete, and the Hub accepts a move only under a valid lease. Agent sessions report outcomes and never write lanes. The holder may voluntarily release the lease at a phase boundary once the phase commit is pushed and its receipt is recorded. Lease loss or voluntary release ends the runner’s authority and makes the item eligible for continuation from its last recorded phase commit.

Blocked is for an explicit operator stop or a genuine unresolved decision or permission request recorded as a typed `human_action`. Machine progress checks and verdicts never park an item in Blocked or fabricate a `human_action`. Surface the reason durably to the human and release executing capacity. Only authorized human action clears the block. Transient machine failures and repeated source failures use the retry loop.

## INV-2 — Instance-owned infrastructure failures

Merged into [INV-3](#inv-3--net-zero-mechanisms).

## INV-3 — Net-zero mechanisms

Keep the orchestration harness thin: the Hub owns board state, observability, leases/fencing, and publish/landing safety, while the AI drives implementation, verification, and in-session cross-model review (`request_review`) from `WORKFLOW.md` and `AGENTS.md`. Use one execution loop and retry owner. Adding or expanding a protection or recovery mechanism requires removing or consolidating one. Reuse valid phase receipts, repair rejected work in place and decide the next phase from current workflow intent, typed dependencies, source, review, access, lease and capacity. Subscription usage never affects dispatch, claim eligibility, capacity, scheduling or retries. Committed repository workflow and policy changes (`detent.yaml` / `WORKFLOW.md`) from authorized runners auto-adopt without manual approval, and worker launches are never rejected for `policy_id` drift against a lease.

Infrastructure failures belong to the instance. Retry transient failures with capped jittered backoff and keep valid work and receipts. Feed source-fixable finalization failures back into the active AI session as a correction before failing an attempt. Reconcile uncertain publication against the remote ref: a match with the intended SHA confirms publication, an unchanged or absent ref permits a compare-and-swap push, and a moved ref returns the item to Rework.

Lease renewal proves ownership only. The execution owner bounds implementation with an outer session deadline and the provider's transport backstop. Command cancellation, resource controls and execution fencing retain their distinct authority. Provider timeouts, session expiration, failed checks and review findings feed bounded, source-bound evidence directly back into the active session or the next retry under the single retry owner, without requiring an in-band round judge. Silence, activity and commits alone cannot establish progress. Async observational diagnosis may inspect attempt history to explain recurring non-progress or propose a repair, but it holds no dispatch veto and no lane-writing authority.

## INV-4 — Native merge queue

Moved to [Delivery policy](../WORKFLOW.md#delivery-policy).

## INV-5 — Local validation and release evidence

Acceptance and release decisions require authentic evidence bound to the exact source, platform (`GOOS`/`GOARCH`), toolchain, and relevant inputs. Reuse it only while those inputs remain valid. [WORKFLOW.md](../WORKFLOW.md#evidence-policy) specifies the commands, independent reviews and release authority.

## INV-6 — Isolated agent home

Workers never inherit the operator's agent instructions or write to the
operator's transcript storage, for any backend. Repository instructions and
the Detent-provided worktree remain authoritative. Codex workers run with an
isolated Codex home; resuming a persisted thread copies only that thread into
the isolated profile and leaves the host copy unchanged.

## INV-7 — Machine issue identity

Machine defects have stable provenance and fingerprints. Update the existing incident only when evidence or disposition changes. Respect human cancellation and allow explicitly authorized, already-deduplicated filing without another confirmation. Retain historical occurrences without per-round issue narration.

## INV-8 — No strict freshness protection

Moved to [Delivery policy](../WORKFLOW.md#delivery-policy).

## INV-9 — Retired mechanisms

Merged into [INV-3](#inv-3--net-zero-mechanisms).

## INV-10 — Priority only picks the next job

Priority chooses the next executable work. Active work keeps its execution slot, and retained item leases reserve no idle execution slots. Enforce configured capacity and access limits and explicit operator stops using current facts.

## INV-11 — Retired

## INV-12 — Native toolchain caches

Use native toolchain caches for speed only, preserving configured environments and active process outputs. Workspace and cache cleanup must preserve live work.

## INV-13 — A board card is a title and one status line

Moved to the [work-board contract](design-system/patterns.md#work-board-and-issues).

## INV-14 — Workers never wait on a human question

Merged into [INV-1](#inv-1--lane-ownership).

## INV-15 — Visible UI changes require a human-authored issue

Every user-facing surface is covered: the Cloud app (`web/conversation`),
Hub server-rendered pages and the local Templ dashboard. A change may add
visible elements or content only when a human-authored issue names the surface
or feature they belong to. A human-authored feature issue authorizes the whole
surface it describes, including the rows, controls, states, empty and error
copy and responsive layout that surface needs; it does not have to enumerate
each element. Machine-filed issues, agent-expanded scope and "while I was
here" additions never qualify.

Removing UI or fixing an existing element in place without adding visible
content does not need that approval. Agent diagnostics, coverage, provenance
and debugging data belong in existing API and MCP reads and logs. Never add
UI to make them observable, including on Diagnostics, behind toggles or debug
flags. Agents describe proposed UI additions in their outcome or file Backlog
work for a human to author or rewrite; they do not build them.

## INV-16 — The Hub carries execution context and Git carries source

<a id="inv-16--the-tracker-database-is-the-only-shared-knowledge-channel"></a>

The Hub carries issue direction, phase receipts, verdicts and findings. Git carries source commits. Agents never carry execution state through repository notes or machine issue-comment streams. Human discussion and final outcomes remain in the tracker.

## INV-17 — Hub-owned assignment and retained item worktrees

<a id="inv-17--runners-are-stateless-like-github-actions-runners"></a>

The Hub alone owns assignment and execution authority through one fenced, renewable item lease. A runner may retain the same worktree across phases and in-session retries under its current lease to avoid unnecessary reclones. Each completed phase pushes ordinary commits and records commit-bound receipts in the Hub. After lease loss or voluntary phase-boundary handoff, any eligible runner resumes from the last pushed durable commit and current Hub evidence at the first phase without a valid receipt, and uncommitted work may be lost. Cross-runner machine affinity is forbidden: never pin an item to a historical machine or require local disk state from a prior runner to continue or recover.

Runners use their declared install configuration and declared enrollment capabilities (such as platform or compute role). Keep unrelated jobs independent of machine-local state. Never open a local application database, discover configuration by scanning the machine, route work by where it previously ran, or use local files or queues as execution or recovery authority.

## INV-18 — Hub writes stay small

A request's write transaction writes only the rows that request owns. It never
rebuilds rollups, recounts totals, cleans up, backfills or reprojects other
rows. Derived data is maintained by background work, one item per short
transaction, and may lag the request that changed it.

Work inside any write transaction is bounded by the size of the request, never
by the size of history. Reads use the reader pool, never the writer
connection. Stored data shape is governed by
[INV-20](#inv-20--sql-never-reads-or-writes-inside-stored-json): new Hub
columns are typed, never JSON.

## INV-19 — No flaky tests

A test that both passes and fails on the same commit is a High defect. Its owner diagnoses it from the failing run's evidence, then fixes the cause or deletes the test. A flake is never accommodated: no added retries, sleeps, longer timeouts, skips, expected-failure marks or quarantine.

## INV-20 — SQL never reads or writes inside stored JSON

Hub and store SQL never use JSON functions or operators over stored data, including building JSON from stored columns. Every field SQL filters, joins, orders, aggregates, projects or updates is a typed column.

Hub rows hold typed columns only. Audit, history and runtime payloads are written to object storage at write time, and the row keeps a typed reference. Typed read-model tables may hold current page content for display, never serialized history. Existing JSON queries and inline payload columns are migration debt that only shrinks: no change adds one, and a change that touches one moves it.

## INV-21 — Designs hold at ten thousand tenants and runners

Every design is judged at 10,000 tenants and 10,000 runners, with up to 1,000 runners, 100 projects and 1,000,000 attempts of history in one tenant. A choice that only works at today's size is a defect.

Request work is bounded by the request and periodic work by a fixed per-tick budget; neither grows with tenants, runners, items or history. Shared locks, connections and transactions are never held across per-item network calls or object walks. Fleet traffic is jittered and admission is limited per tenant and per runner, so one tenant or a synchronized fleet cannot starve the others.

A Change that adds or modifies a hot path, a shared lock or a periodic job states its cost at this scale in its description.

## INV-22 — Tests never use production credentials or systems

Automated tests and development use isolated fixtures and no production credentials or effects. Explicitly authorized operational release checks follow the [release procedure](../WORKFLOW.md#release) and are recorded as production operations.

Code under test that reads a credential from the environment has it cleared in `TestMain` or replaced with a fake. No development, test or CI environment enables a production credential or can open a connection to a production endpoint.

## INV-23 — The tenant is never a process

The tenant is an attribute of a request, a job and a row, never of a process, binary, physical connection pool, timer, idle goroutine or configuration file. One Hub process serves many organizations. The tenant scope is built once from the verified request or the scheduler's selected tenant, passed explicitly and rechecked where writes commit; it is never read from process-wide state. Background work is one shared, bounded scheduler per process. The only dedicated placement is a shard assignment Cory approves, with a recorded reason.

This invariant incorporates [the multi-tenancy architecture](architecture/multi-tenancy.md) as normative; where they differ, this section wins.

## INV-24 — No unrequested sandboxes, monitors, or artificial restrictions

`native-trusted` (Full access / `danger-full-access`) means native host execution for both agent sessions and validation commands, with zero OS sandboxing, environment stripping, or artificial restrictions. OS sandboxing applies only when `sandbox` isolation is explicitly selected, never silently on `native-trusted` runners.

Implementers and reviewers never invent out-of-scope security boundaries, OS sandboxes, monitors, watchdogs, overwatch loops, or defensive guardrails on an issue that did not ask for them. A bug fix fixes the reported bug; it never adds a new enforcement layer or hypothetical threat-model restriction. If an agent or reviewer believes a new security boundary or monitor is needed, they file a Backlog issue for a human to decide rather than demanding or building it inside an unrelated change.
