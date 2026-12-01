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

async function mountDiagnostics(state: "Blocked" | "Done", unavailable = false, search = "") {
  hub = await startMockHub({ deltaDelayMs: 0, heartbeatMs: 5_000, coordinator: "hub", organization: "seeded", account: "write" });
  const bootstrap = await loadBootstrap(hub.url);
  const issues = (await (await fetch(`${hub.url}${bootstrap.api_base}/projects/proj_alpha/work-items`)).json()) as {
    items: Array<{ work_item_id: string }>;
  };
  const workItemId = issues.items[0]!.work_item_id;
  const terminal = state === "Done";
  const reason = terminal ? "The reviewed change landed" : "Instruction payload exceeds the provider limit";

  const attempt = (index: number) => ({
    attempt_id: `attempt-${index}`,
    lease_id: "lease",
    fencing_token: "1",
    run_id: `run-${index}`,
    policy_id: "policy",
    status: terminal ? "succeeded" : "failed",
    started_at: at(`10:0${6 + index}:00`),
    updated_at: at(`10:0${6 + index}:12`),
    identity: { role: "code", backend: "codex", model: "gpt-6.1-sol" },
    runtime_freshness: "last_known",
    outcome: terminal ? "complete" : "provider error",
    ...(terminal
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
      phase: "completed",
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
  const attempts = terminal ? [attempt(0)] : [attempt(0), attempt(1), attempt(2)];
  const history = [
    ["2026-09-30T21:00:00Z", "Backlog", "Created"],
    [at("10:00:00"), "Todo", "Admitted"],
    [at("10:06:00"), "In Progress", "Runner claimed"],
    [at("10:08:12"), state, reason],
  ].map(([recorded_at, to_state, transitionReason], index) => ({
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
      return Response.json([]);
    }
    if (url.pathname.endsWith(`/work-items/${workItemId}/explanation`)) {
      return unavailable
        ? Response.json({ message: "Explanation unavailable" }, { status: 503 })
        : Response.json({
            observed_at: at("10:10:00"),
            current_lane: { name: state, freshness: "available" },
            latest_transition: { at: at("10:08:12"), reason },
            eligibility: {
              state: "refused",
              source_state: "available",
              current: { state: "refused", reason: terminal ? "Terminal lane" : reason, at: at("10:08:12") },
            },
            required_gate: {
              state: terminal ? "passed" : "pending",
              source_state: "available",
              reason: terminal ? "landed" : "No current change version",
              ...(terminal ? {} : { human_action: ACTION }),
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

describe("issue diagnostics tab", () => {
  it.each(["Blocked", "Done"] as const)("renders %s diagnostics evidence and toggles back to Timeline", async (state) => {
    await mountDiagnostics(state);
    const tab = await screen.findByRole("tab", { name: "Diagnostics" }, httpWait);
    fireEvent.click(tab);
    await waitFor(() => expect(tab.getAttribute("aria-selected")).toBe("true"), httpWait);
    const panel = await screen.findByTestId("issue-diagnostics", {}, httpWait);
    await within(panel).findByRole("heading", { name: "Evidence" }, httpWait);
    await waitFor(() => expect(within(panel).queryByText("Loading diagnostics…")).toBeNull(), httpWait);

    const decisionRow = within(panel).getByText("historical scheduler decision").parentElement;
    expect(decisionRow?.textContent).toContain("unavailable");
    expect(within(panel).getByText("gpt-6.1-sol · high")).toBeTruthy();

    if (state === "Blocked") {
      expect(within(panel).getByText("failed ×3")).toBeTruthy();
      expect(within(panel).getAllByText(ACTION).length).toBeGreaterThan(0);
      expect(within(panel).getByText("6,000")).toBeTruthy();
    } else {
      expect(within(panel).getByText("This issue is Done.")).toBeTruthy();
      expect(within(panel).getByText("No further execution is scheduled.")).toBeTruthy();
    }

    fireEvent.click(screen.getByRole("tab", { name: "Timeline" }));
    await waitFor(() => expect(screen.queryByTestId("issue-diagnostics")).toBeNull(), httpWait);
  });

  it("retains the tab and shows unavailable states with Retry diagnostics", async () => {
    await mountDiagnostics("Blocked", true);
    fireEvent.click(await screen.findByRole("tab", { name: "Diagnostics" }, httpWait));
    await screen.findByText("Current state explanation unavailable.", {}, httpWait);
    expect(screen.getByText("Attempts unavailable.")).toBeTruthy();
    expect(screen.getByRole("button", { name: "Retry diagnostics" })).toBeTruthy();
  });

  it("deep-links to the Diagnostics tab via ?tab=diagnostics", async () => {
    await mountDiagnostics("Blocked", false, "?tab=diagnostics");
    const tab = await screen.findByRole("tab", { name: "Diagnostics" }, httpWait);
    await waitFor(() => expect(tab.getAttribute("aria-selected")).toBe("true"), httpWait);
    const panel = await screen.findByTestId("issue-diagnostics", {}, httpWait);
    await within(panel).findByRole("heading", { name: "Evidence" }, httpWait);
  });
});
