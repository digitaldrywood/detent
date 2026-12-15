// @vitest-environment jsdom
import { RegistryProvider } from "@effect/atom-react";
import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { createMemoryHistory, RouterProvider } from "@tanstack/react-router";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { startMockHub, type MockHub } from "../../dev/mock-hub.ts";
import { ClientContext } from "../../src/app/client.ts";
import { makeRouter } from "../../src/app/router.tsx";
import { clearBoardCache } from "../../src/app/work/lib/boardStore.ts";
import { loadBootstrap, makeClient, type ConversationClient } from "../../src/runtime/bootstrap.ts";
import { fetchEventStreamTransport } from "../../src/runtime/rpc/sse.ts";

let hub: MockHub | undefined;
let client: ConversationClient | undefined;

const httpWait = { timeout: 10_000 };
const at = (time: string) => `2026-10-01T${time}Z`;
const ACTION = "Reduce the instruction payload before resuming this issue.";

Object.defineProperty(globalThis, "scrollTo", { value: () => {}, writable: true });
if (typeof globalThis.ResizeObserver === "undefined") {
  globalThis.ResizeObserver = class {
    observe() {}
    unobserve() {}
    disconnect() {}
  } as unknown as typeof ResizeObserver;
}
if (typeof window.matchMedia !== "function") {
  Object.defineProperty(window, "matchMedia", {
    writable: true,
    value: () => ({
      matches: false,
      media: "",
      onchange: null,
      addListener: () => {},
      removeListener: () => {},
      addEventListener: () => {},
      removeEventListener: () => {},
      dispatchEvent: () => false,
    }),
  });
}

const nativeFetch = globalThis.fetch;

const sameRealmFetch: typeof globalThis.fetch = (input, init) => {
  const { signal: _abort, ...rest } = (init ?? {}) as RequestInit;
  return nativeFetch(input as string, rest);
};

beforeEach(() => {
  vi.stubGlobal("fetch", sameRealmFetch);
});

afterEach(async () => {
  cleanup();
  clearBoardCache();
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
  client?.handles.clear();
  client = undefined;
  await hub?.close();
  hub = undefined;
});

async function mountDiagnostics(state: "Blocked" | "In Progress" | "Done", unavailable = false, search = "") {
  hub = await startMockHub({ deltaDelayMs: 0, heartbeatMs: 5_000, coordinator: "hub", organization: "seeded", account: "write" });
  const bootstrap = await loadBootstrap(hub.url);
  const issues = (await (await fetch(`${hub.url}${bootstrap.api_base}/projects/proj_alpha/work-items`)).json()) as {
    items: Array<{ work_item_id: string }>;
  };
  const workItemId = issues.items[0]!.work_item_id;
  const terminal = state === "Done";
  const inProgress = state === "In Progress";
  const reason = terminal
    ? "The reviewed change landed"
    : inProgress
      ? "Runner claimed"
      : "Instruction payload exceeds the provider limit";

  const attempt = (index: number) => ({
    attempt_id: `attempt-${index}`,
    lease_id: "lease",
    fencing_token: "1",
    run_id: `run-${index}`,
    policy_id: "policy",
    status: terminal ? "succeeded" : inProgress ? "running" : "failed",
    started_at: at(`10:0${6 + index}:00`),
    updated_at: at(`10:0${6 + index}:12`),
    identity: { role: "code", backend: "codex", model: "gpt-6.1-sol" },
    runtime_freshness: "last_known",
    outcome: terminal ? "complete" : inProgress ? "running" : "provider error",
    ...(terminal || inProgress
      ? {}
      : {
          terminal_failure: {
            summary:
              index === 1
                ? "codex turn/start:\n Input exceeds the maximum length of 1048576"
                : "codex turn/start: Input exceeds the maximum length of 1048576",
          },
          disposition: { status: "blocked", human_action: true, final_summary: ACTION },
        }),
    usage: [{ input: 1200, output: 800, cost_estimate: 0.01, currency: "USD" }],
    runtime: {
      phase: inProgress ? "executing" : "completed",
      identity: { resolved_model: { value: "gpt-6.1-sol" }, reasoning_effort: { value: "high" } },
      activity: {
        stage: "code",
        coverage: "recorded",
        instructions: [
          { name: "AGENTS.md", sha256: "a".repeat(64) },
          { name: "CLAUDE.md", sha256: "b".repeat(64) },
        ],
        timing_summary: {
          breakdown: {
            elapsed_seconds: 12,
            observed_seconds: 10,
            unknown_seconds: 2,
            concurrent_seconds: 0,
            by_kind_seconds: { tool_execution: 4, provider_response: 6 },
          },
        },
      },
    },
  });
  const attempts = terminal || inProgress ? [attempt(0)] : [attempt(0), attempt(1), attempt(2)];
  const historyRows: Array<[string, string, string]> = inProgress
    ? [
        ["2026-09-30T21:00:00Z", "Backlog", "Created"],
        [at("10:00:00"), "Todo", "Admitted"],
        [at("10:06:00"), "In Progress", reason],
      ]
    : [
        ["2026-09-30T21:00:00Z", "Backlog", "Created"],
        [at("10:00:00"), "Todo", "Admitted"],
        [at("10:06:00"), "In Progress", "Runner claimed"],
        [at("10:08:12"), state, reason],
      ];
  const history = historyRows.map(([recorded_at, to_state, transitionReason], index) => ({
    event_id: `transition-${index}`,
    organization_id: "org_mock",
    project_id: "proj_alpha",
    aggregate_type: "work_item",
    aggregate_id: workItemId,
    aggregate_sequence: String(index + 1),
    type: "workflow.transitioned",
    schema_version: 1,
    recorded_at,
    actor: { kind: "human", principal_id: "owner" },
    data: { to_state, reason: transitionReason },
  }));

  const changeRecord = {
    change_id: "chg_1486",
    organization_id: "org_mock",
    project_id: "proj_alpha",
    work_item_id: workItemId,
    linked_issues: [workItemId],
    title: "feat(web): reorganize issue page",
    body: "Moves mechanism evidence to its own tab.",
    current_version_id: "ver_1",
    revision: "1",
    created_at: at("10:07:00"),
    updated_at: at("10:08:00"),
  };
  const changeDetail = {
    change: changeRecord,
    versions: [
      {
        base_sha: "0".repeat(40),
        head_sha: "abcdef1234567890abcdef1234567890abcdef12",
        merge_base_sha: "0".repeat(40),
        repository: "example-org/example-project",
        code: { kind: "patch", uri: "artifact://patch", sha256: "c".repeat(64), availability: "available" },
        artifacts: [],
        policy_id: "policy",
        version_id: "ver_1",
        change_id: "chg_1486",
        number: "1",
        policy: {
          schema: 1,
          policy_id: "policy",
          source_revision: "1",
          source_digest: "d".repeat(64),
          config_digest: "e".repeat(64),
          requirements: {},
          gates: {},
        },
        review_policy: { review_policy_id: "rp_1", policy_id: "policy", require_review: true, required_checks: [] },
        checks: [],
        actor: { kind: "runner", principal_id: "runner-studio" },
        created_at: at("10:07:00"),
      },
    ],
    reviews: [],
    checks: [],
    discussion: [],
    summary: {
      native_review: terminal ? "approved" : "pending",
      external_review: "none",
      checks: "passed",
      status: terminal ? "merged" : "ready",
      messages: [],
    },
  };

  const interceptedFetch: typeof globalThis.fetch = async (input, init) => {
    const url = new URL(String(input), hub!.url);
    if (url.pathname.endsWith(`/work-items/${workItemId}`)) {
      const response = await sameRealmFetch(input, init);
      const issue = await response.json();
      return Response.json({
        ...issue,
        title: "Investigate instruction payload limit",
        body: "Make the held issue and its recorded attempts understandable.",
        state,
        terminal,
        dependencies: [],
        blockers: [],
        updated_at: at("10:08:12"),
        ...(state === "Blocked"
          ? {
              decision_request: {
                summary: "Instruction payload exceeds the provider context limit.",
                question: "How should we shrink the instruction payload?",
                custom_allowed: true,
                options: [
                  {
                    label: "Trim AGENTS.md",
                    consequence: "Keeps only normative rules and resumes in Rework.",
                    target_state: "Rework",
                    recommended: true,
                  },
                  {
                    label: "Split issue",
                    consequence: "Returns the item to Todo for decomposition.",
                    target_state: "Todo",
                  },
                ],
                requested_at: at("10:08:12"),
                source_lane: "In Progress",
              },
            }
          : {}),
      });
    }
    if (url.pathname.endsWith(`/work-items/${workItemId}/source-recovery`)) {
      return Response.json({
        work_item_id: workItemId,
        revision: "1",
        attempt_id: "attempt-0",
        version_id: "ver_1",
        head_sha: "abcdef1234567890abcdef1234567890abcdef12",
        base_sha: "0".repeat(40),
        source_runner_id: "runner-studio",
        source_runner_name: "Studio Runner",
        source_machine_id: "machine-studio",
        destination_runner_id: "",
        available: true,
        quiesced: !inProgress,
        reason: inProgress ? "Attempt is still running" : "Retained checkpoint is ready for transfer",
        destinations: [{ runner_id: "runner-mini", name: "Mini Runner" }],
      });
    }
    if (url.pathname.endsWith(`/work-items/${workItemId}/attempts`)) {
      return unavailable
        ? Response.json({ message: "Attempts unavailable" }, { status: 503 })
        : Response.json({ items: attempts });
    }
    if (url.pathname.endsWith(`/work-items/${workItemId}/history`)) {
      return Response.json({ items: history });
    }
    if (url.pathname.endsWith(`/work-items/${workItemId}/changes`)) {
      return Response.json([changeRecord]);
    }
    if (url.pathname.endsWith(`/changes/${changeRecord.change_id}`)) {
      return Response.json(changeDetail);
    }
    if (url.pathname.endsWith(`/work-items/${workItemId}/explanation`)) {
      return unavailable
        ? Response.json({ message: "Explanation unavailable" }, { status: 503 })
        : Response.json({
            observed_at: at("10:10:00"),
            current_lane: { name: state, freshness: "available" },
            latest_transition: { at: at(inProgress ? "10:06:00" : "10:08:12"), reason },
            eligibility: {
              state: inProgress ? "running" : "refused",
              source_state: "available",
              current: {
                state: inProgress ? "running" : "refused",
                reason: terminal ? "Terminal lane" : reason,
                at: at(inProgress ? "10:06:00" : "10:08:12"),
              },
            },
            required_gate: {
              state: terminal ? "passed" : "pending",
              source_state: "available",
              reason: terminal ? "landed" : "No current change version",
              ...(state === "Blocked" ? { human_action: ACTION } : {}),
            },
            reasons: [],
            sources: [
              { name: "native_item", state: "available" },
              { name: "native_attempt", state: "available" },
              { name: "runtime", state: "last_known" },
              { name: "historical_scheduler_decision", state: "unavailable" },
            ],
            native_runtime: {
              capacity: [
                { runner_id: "runner-studio", observed_at: at("10:08:12"), available: 2, health: "healthy", exclusions: [] },
              ],
              unavailable: ["historical_scheduler_decision"],
            },
          });
    }
    return sameRealmFetch(input, init);
  };
  vi.stubGlobal("fetch", interceptedFetch);

  client = makeClient({ origin: hub.url, bootstrap, transport: fetchEventStreamTransport(sameRealmFetch), fetch: interceptedFetch, heartbeatTimeoutMs: 20_000 });
  const router = makeRouter(createMemoryHistory({ initialEntries: [`/work/i/${workItemId}${search}`] }));
  await router.load();
  await act(async () => {
    render(
      <RegistryProvider>
        <ClientContext.Provider value={client!}>
          <RouterProvider router={router} />
        </ClientContext.Provider>
      </RegistryProvider>,
    );
  });
}

describe("issue detail tabs: Overview, Timeline, and Evidence", () => {
  it.each(["Blocked", "In Progress", "Done"] as const)(
    "assigns human-first sections to Overview and mechanism sections to Evidence for %s items",
    async (state) => {
      await mountDiagnostics(state);

      const overviewTab = await screen.findByRole("tab", { name: "Overview" }, httpWait);
      const timelineTab = screen.getByRole("tab", { name: "Timeline" });
      const evidenceTab = screen.getByRole("tab", { name: "Evidence" });
      expect(overviewTab.getAttribute("aria-selected")).toBe("true");
      expect(timelineTab.getAttribute("aria-selected")).toBe("false");
      expect(evidenceTab.getAttribute("aria-selected")).toBe("false");

      const overviewPanel = await screen.findByTestId("issue-overview-panel", {}, httpWait);
      const timelinePanel = screen.getByTestId("issue-timeline-panel");
      expect(overviewPanel.hidden).toBe(false);
      expect(timelinePanel.hidden).toBe(true);
      const summary = within(overviewPanel).getByTestId("issue-overview-summary");
      const body = within(overviewPanel).getByTestId("issue-body");

      // DecisionCard appears first only on Blocked items with a decision request, and keeps its draft across tab switches.
      if (state === "Blocked") {
        const decisionCard = within(overviewPanel).getByTestId("decision-card");
        expect(within(decisionCard).getByText("How should we shrink the instruction payload?")).toBeTruthy();
        expect(Boolean(decisionCard.compareDocumentPosition(summary) & Node.DOCUMENT_POSITION_FOLLOWING)).toBe(true);
        fireEvent.click(within(decisionCard).getByTestId("decision-option-custom"));
        const customReply = within(decisionCard).getByTestId("decision-custom-input") as HTMLTextAreaElement;
        fireEvent.change(customReply, { target: { value: "Keep AGENTS.md and trim examples" } });
      } else {
        expect(within(overviewPanel).queryByTestId("decision-card")).toBeNull();
      }

      // Overview summary precedes body and shows State, Lane with entry time, one-line Latest reason, and Change link with review state + SHA.
      expect(Boolean(summary.compareDocumentPosition(body) & Node.DOCUMENT_POSITION_FOLLOWING)).toBe(true);
      expect(within(summary).getByText("State")).toBeTruthy();
      expect(within(summary).getByText("Lane")).toBeTruthy();
      expect(within(summary).getByText("Latest reason")).toBeTruthy();
      expect(within(summary).getByText("Change")).toBeTruthy();
      expect(within(summary).getAllByText(state).length).toBeGreaterThan(0);
      expect(summary.textContent).toContain("entered ");
      expect(summary.textContent).toContain(
        state === "Done"
          ? "The reviewed change landed"
          : state === "In Progress"
            ? "Runner claimed"
            : "Instruction payload exceeds the provider limit",
      );
      expect(within(summary).getByRole("button", { name: "feat(web): reorganize issue page" })).toBeTruthy();
      expect(summary.textContent).toContain(state === "Done" ? "merged" : "ready");
      expect(summary.textContent).toContain("abcdef123456");

      // Body, Add sub-issues, and Resources remain in Overview; mechanism evidence and Timeline are excluded.
      expect(within(body).getByText("Make the held issue and its recorded attempts understandable.")).toBeTruthy();
      expect(within(overviewPanel).getByTestId("add-sub-issues")).toBeTruthy();
      expect(within(overviewPanel).queryByTestId("issue-diagnostics")).toBeNull();
      expect(within(overviewPanel).queryByRole("heading", { name: "Source recovery" })).toBeNull();
      expect(within(overviewPanel).queryByRole("heading", { name: "Why it is not running" })).toBeNull();
      expect(within(overviewPanel).queryByTestId("issue-activity")).toBeNull();

      // Switch to Evidence tab: every mechanism section is relocated here in order.
      fireEvent.click(evidenceTab);
      await waitFor(() => {
        expect(evidenceTab.getAttribute("aria-selected")).toBe("true");
        expect(overviewPanel.hidden).toBe(true);
        expect(timelinePanel.hidden).toBe(true);
      }, httpWait);
      const panel = await screen.findByTestId("issue-diagnostics", {}, httpWait);
      await within(panel).findByRole("heading", { name: "Evidence" }, httpWait);
      await waitFor(() => expect(within(panel).queryByText("Loading diagnostics…")).toBeNull(), httpWait);

      const verdictHeading = within(panel).getByRole("heading", { name: "Verdict" });
      const clockHeading = within(panel).getByRole("heading", { name: "Clock" });
      const recoveryHeading = await within(panel).findByRole("heading", { name: "Source recovery" }, httpWait);
      expect(within(panel).getByText(/Source runner: Studio Runner/)).toBeTruthy();
      const eligibilityHeading = within(panel).getByRole("heading", { name: "Why it is not running" });
      const attemptsHeading = within(panel).getByRole("heading", { name: "Attempts" });
      const activityHeading = within(panel).getByRole("heading", { name: "Last attempt activity" });
      const snapshotsHeading = within(panel).getByRole("heading", { name: "Instruction snapshots" });
      const evidenceHeading = within(panel).getByRole("heading", { name: "Evidence" });

      const orderedHeadings = [
        verdictHeading,
        clockHeading,
        recoveryHeading,
        eligibilityHeading,
        attemptsHeading,
        activityHeading,
        snapshotsHeading,
        evidenceHeading,
      ];
      for (let i = 0; i < orderedHeadings.length - 1; i++) {
        expect(
          Boolean(orderedHeadings[i]!.compareDocumentPosition(orderedHeadings[i + 1]!) & Node.DOCUMENT_POSITION_FOLLOWING),
        ).toBe(true);
      }

      const decisionRow = within(panel).getByText("historical scheduler decision").parentElement;
      expect(decisionRow?.textContent).toContain("unavailable");
      expect(within(panel).getByText("gpt-6.1-sol · high")).toBeTruthy();

      if (state === "Blocked") {
        expect(within(panel).getByText("failed ×3")).toBeTruthy();
        expect(within(panel).getAllByText(ACTION).length).toBeGreaterThan(0);
        expect(within(panel).getByText("6,000")).toBeTruthy();
      } else if (state === "Done") {
        expect(within(panel).getByText("This issue is Done.")).toBeTruthy();
        expect(within(panel).getByText("No further execution is scheduled.")).toBeTruthy();
      } else {
        expect(within(panel).getByText("running")).toBeTruthy();
      }

      // Switch to Timeline tab: preserves ActivityFeed and composer, hides Overview and unmounts Evidence.
      fireEvent.click(timelineTab);
      await waitFor(() => expect(timelineTab.getAttribute("aria-selected")).toBe("true"), httpWait);
      await waitFor(() => {
        expect(timelinePanel.hidden).toBe(false);
        expect(overviewPanel.hidden).toBe(true);
        expect(screen.queryByTestId("issue-diagnostics")).toBeNull();
      }, httpWait);
      expect(within(timelinePanel).getByTestId("issue-activity")).toBeTruthy();
      expect(within(timelinePanel).getByRole("textbox", { name: "Comment" })).toBeTruthy();
      if (state === "Blocked") {
        fireEvent.click(overviewTab);
        await waitFor(() => expect(overviewPanel.hidden).toBe(false), httpWait);
        const preservedReply = within(overviewPanel).getByTestId("decision-custom-input") as HTMLTextAreaElement;
        expect(preservedReply.value).toBe("Keep AGENTS.md and trim examples");
      }
    },
  );

  it("retains the Evidence tab and shows unavailable states with Retry diagnostics", async () => {
    await mountDiagnostics("Blocked", true);
    fireEvent.click(await screen.findByRole("tab", { name: "Evidence" }, httpWait));
    await screen.findByText("Current state explanation unavailable.", {}, httpWait);
    expect(screen.getByText("Attempts unavailable.")).toBeTruthy();
    expect(screen.getByRole("button", { name: "Retry diagnostics" })).toBeTruthy();
  });

  it.each(["?tab=evidence", "?tab=diagnostics"])(
    "deep-links to the Evidence tab via %s",
    async (search) => {
      await mountDiagnostics("Blocked", false, search);
      const tab = await screen.findByRole("tab", { name: "Evidence" }, httpWait);
      await waitFor(() => expect(tab.getAttribute("aria-selected")).toBe("true"), httpWait);
      const panel = await screen.findByTestId("issue-diagnostics", {}, httpWait);
      await within(panel).findByRole("heading", { name: "Evidence" }, httpWait);
    },
  );

  it("deep-links to the Timeline tab via ?tab=timeline", async () => {
    await mountDiagnostics("In Progress", false, "?tab=timeline");
    const tab = await screen.findByRole("tab", { name: "Timeline" }, httpWait);
    await waitFor(() => expect(tab.getAttribute("aria-selected")).toBe("true"), httpWait);
    await screen.findByTestId("issue-activity", {}, httpWait);
  });
});
