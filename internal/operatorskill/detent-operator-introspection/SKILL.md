---
name: detent-operator-introspection
description: Answer read-only operator questions about one issue in a running Detent instance, including its lane, latest transition, active work, eligibility, required gate, and evidence freshness. Use when asked why an issue is stuck, whether it is being worked, why it is not advancing, or how trustworthy Detent's current answer is.
---

# Detent operator introspection

Bundle version: 3

Expected response schema: 3

Read the issue once with the Detent Hub MCP `explain_item`. Pass `organization_id`, `project_id` and `reference`, where the reference is an issue number, canonical identifier or work item ID. One response covers every question below, so reuse it instead of reading again. Add `include: ["summary"]` for a quick lane or eligibility answer; the summary omits sessions, capacity and full evidence.

If the Detent Hub MCP is not connected, say so and stop. Ask the operator for the organization, project or issue reference when one is missing.

## Decision tree

### Current lane or latest transition

Use for questions such as "Why is this issue in this lane?" Read `current_lane` and `latest_transition`, including `from`, `to`, `reason`, `reason_detail`, `at`, and `provenance`.

Stop: Report the lane and transition with their observation times when the evidence is available or live.

Escalate: Give the returned source limitations when no transition evidence supports a conclusion.

### Active work

Use for questions such as "Is this issue actually being worked on?" Read `attempt`, `sessions`, and `native_runtime`, with their status, phase, heartbeat, completion, and source fields. Do not infer active work from the lane alone.

Stop: Report whether the response shows a current attempt or session, and distinguish an absent record from unavailable evidence.

Escalate: Name the exact unavailable or stale source when the returned evidence cannot establish liveness.

### Eligibility or required gate

Use for questions such as "Why is this issue not advancing?" Read `eligibility`, including `current` and the per-runner `refusals`, then `dependencies`, `reasons`, and `required_gate`. Prefer recorded refusal, wait, and gate reasons over inference. A refusal applies to the runner it names, not to every runner.

Stop: Report the recorded eligibility and gate states and their reasons when the response supplies them.

Escalate: Name the unknown or unavailable fields when no reason is recorded. Do not invent fleet policy to explain the gap.

### Evidence confidence

Use for questions such as "How current or trustworthy is this answer?" Read `observed_at`, `current_lane.freshness`, `current_lane.degraded`, `latest_transition.provenance`, `sources`, and `evidence`.

Stop: Treat only `live` evidence as current. Treat `available` as readable, then assess its observation, selection, heartbeat, and completion timestamps before describing it as current. Treat transition attribution as established only when `latest_transition.provenance.trustworthy` is true; otherwise report its `trustworthy_since` boundary and preserve the recorded origin as unverified history. Label `last_known`, `expired`, `unavailable`, or `corrupt` evidence explicitly.

Escalate: Escalate when degraded or missing evidence prevents the requested conclusion. A successful response with degraded fields is still a success, not permission to use another data source.

## Interpret read outcomes

- Success: Require `schema` to equal 3 and `found` to be true. Answer from the returned fields and cite degraded or last-known sources. On another schema, stop and report that this skill needs an update.
- `access_denied`: The connection cannot read that organization or project, or the project ID is wrong. Stop and ask the operator to check both. Do not attempt to recover credential plaintext.
- Issue not found: No issue matches the reference in the selected project. Stop and ask the operator to verify both values.
- Ambiguous identity: The reference matches more than one issue. Stop and ask for the work item ID or canonical identifier.
- `service_unavailable`: The Hub could not complete the read. A reference that does not exist can also produce this, so check the reference before retrying once, then escalate with the correlation ID.

## Boundaries

Use only the read described above. Never substitute raw database access, dashboard HTML scraping, log searches, plaintext credential recovery, mutating commands, or proposal tools. Keep installation outside repository `.detent/skills` directories; those files are worker-task metadata, not ambient operator skills. Follow any fleet-specific process only from the operator's own workflow documentation.
