// @vitest-environment jsdom
import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";

import {
  buildLocalAITriagePrompt,
  canAccessBacklogTriage,
  TRIAGE_APPLY_BATCH_SIZE,
  type ApplyTriageInput,
  type TriageApplyResponse,
  type TriageHttpClient,
  type TriageSession,
  type TriageSessionItemView,
  type TriageSessionResponse,
} from "../src/app/work/lib/triageHttp.ts";
import { TriageLauncherDialog } from "../src/app/work/components/TriageLauncherDialog.tsx";
import { TriageSessionView } from "../src/app/work/components/TriageSessionView.tsx";

const releaseBarriers: Array<() => void> = [];

afterEach(() => {
  while (releaseBarriers.length > 0) {
    releaseBarriers.pop()?.();
  }
  cleanup();
  vi.useRealTimers();
  vi.restoreAllMocks();
});

function makeSession(overrides: Partial<TriageSession> = {}): TriageSession {
  return {
    organization_id: "org_example",
    project_id: "prj_alpha",
    id: "ts_123",
    title: "Weekly Backlog Triage",
    source_kind: "local_ai",
    status: "active",
    created_at: "2026-12-15T00:00:00Z",
    updated_at: "2026-12-15T00:00:00Z",
    total_items: 2,
    pending_items: 2,
    applied_items: 0,
    decided_items: 1,
    edited_items: 0,
    failed_items: 0,
    ...overrides,
  };
}

function makeItem(overrides: Partial<TriageSessionItemView> = {}): TriageSessionItemView {
  return {
    organization_id: "org_example",
    project_id: "prj_alpha",
    session_id: "ts_123",
    work_item_id: "wi_1",
    bucket_key: "ready",
    bucket_label: "Ready to Ship",
    bucket_order: 0,
    item_order: 0,
    ai_summary: "Well-scoped bug fix",
    ai_recommendation: "todo",
    ai_rationale: "Clear repro and tests",
    staged_action: "todo",
    staged_priority: 1,
    staged_note: "",
    decision_origin: "ai_proposed",
    applied_at: null,
    last_error_code: "",
    last_error_message: "",
    updated_at: "2026-12-15T00:00:00Z",
    issue: {
      work_item_id: "wi_1",
      number: 101,
      identifier: "prj_alpha#101",
      title: "Fix retry jitter",
      body: "## Problem\nRetry jitter overflows.",
      state: "Backlog",
      priority: 1,
      labels: ["reliability"],
      assignees: [],
      revision: "3",
      created_at: "2026-12-10T00:00:00Z",
      updated_at: "2026-12-14T00:00:00Z",
    },
    ...overrides,
  };
}

function makeMockApi(overrides: Partial<TriageHttpClient> = {}): TriageHttpClient {
  return {
    listSessions: vi.fn().mockResolvedValue({ sessions: [] }),
    createSession: vi.fn().mockResolvedValue({
      session: makeSession({ status: "waiting", total_items: 0, pending_items: 0 }),
      items: [],
    }),
    getSession: vi.fn().mockResolvedValue({ session: makeSession(), items: [] }),
    updateSession: vi.fn().mockResolvedValue({ session: makeSession() }),
    updateItemStage: vi.fn().mockImplementation(async (_prj, _sid, wid, input) => ({
      item: makeItem({
        work_item_id: wid,
        staged_action: input.staged_action,
        staged_target_project_id: input.staged_target_project_id ?? "",
        staged_priority: input.staged_priority ?? null,
        staged_note: input.staged_note ?? "",
        decision_origin: input.decision_origin ?? "user_edited",
      }),
    })),
    clearBucket: vi.fn().mockResolvedValue({
      session: makeSession({ decided_items: 0, edited_items: 0 }),
      items: [makeItem({ staged_action: "none", decision_origin: "none", staged_priority: null })],
    }),
    applySession: vi.fn().mockResolvedValue({
      session: makeSession({ status: "completed", pending_items: 0, applied_items: 2 }),
      succeeded_count: 2,
      failed_count: 0,
      results: [],
    }),
    analyzeWithLuna: vi.fn().mockResolvedValue({ session: makeSession(), items: [] }),
    ...overrides,
  };
}

describe("TriageLauncherDialog", () => {
  it("switches modes and copies the Local AI MCP prompt with org, project, and session IDs", async () => {
    const writeText = vi.fn().mockResolvedValue(undefined);
    Object.defineProperty(navigator, "clipboard", {
      value: { writeText },
      configurable: true,
    });
    const api = makeMockApi();
    const onSessionReady = vi.fn();

    render(
      <TriageLauncherDialog
        open={true}
        organizationId="org_example"
        projectId="prj_alpha"
        projectName="Alpha Project"
        backlogCount={42}
        api={api}
        onClose={vi.fn()}
        onSessionReady={onSessionReady}
      />,
    );

    // Local AI mode is selected by default; AI prompt label has whitespace-nowrap.
    expect(screen.getByTestId("triage-panel-local-ai")).toBeTruthy();
    const aiPromptLabel = screen.getByText("AI prompt");
    expect(aiPromptLabel.className).toContain("whitespace-nowrap");

    // Clicking Copy AI Prompt creates a waiting session and copies prompt with org/project/session IDs.
    fireEvent.click(screen.getByTestId("triage-copy-prompt"));
    await waitFor(() => expect(writeText).toHaveBeenCalledTimes(1));
    const copied = writeText.mock.calls[0]![0] as string;
    expect(copied).toContain("org_example");
    expect(copied).toContain("prj_alpha");
    expect(copied).toContain("ts_123");
    expect(copied).toContain("work_bulk_export");
    expect(copied).toContain("upsert_triage_items");

    // Switch to Luna mode.
    fireEvent.click(screen.getByTestId("triage-mode-luna"));
    expect(screen.getByTestId("triage-panel-luna")).toBeTruthy();

    // Switch to Manual mode and start.
    fireEvent.click(screen.getByTestId("triage-mode-manual"));
    expect(screen.getByTestId("triage-panel-manual")).toBeTruthy();
    fireEvent.click(screen.getByTestId("triage-start-manual"));
    await waitFor(() => expect(onSessionReady).toHaveBeenCalledTimes(1));
  });

  it("builds a prompt referencing work_bulk_export and upsert_triage_items", () => {
    const prompt = buildLocalAITriagePrompt({
      organizationId: "org_1",
      projectId: "prj_1",
      sessionId: "ts_9",
      projectName: "Demo",
    });
    expect(prompt).toContain("org_1");
    expect(prompt).toContain("prj_1");
    expect(prompt).toContain("ts_9");
    expect(prompt).toContain("work_bulk_export");
    expect(prompt).toContain("upsert_triage_items");
    expect(prompt).toContain("omit `organization_id` on an org-scoped `/organizations/.../mcp` connection");
  });

  it("hides Backlog Triage entry completely from Reporters", () => {
    expect(
      canAccessBacklogTriage({
        projectId: "prj_1",
        canCreate: true,
        actorRole: "reporter",
        organizationId: "org_1",
      }),
    ).toBe(false);
    expect(
      canAccessBacklogTriage({
        projectId: "prj_1",
        canCreate: true,
        actorRole: "member",
        organizationId: "org_1",
      }),
    ).toBe(true);
    expect(
      canAccessBacklogTriage({
        projectId: null,
        canCreate: true,
        actorRole: "owner",
        organizationId: "org_1",
      }),
    ).toBe(false);
  });
});

describe("TriageSessionView", () => {
  it("renders AI-proposed vs Edited by you badges, handles keyboard shortcuts, Clear Bucket Marks, and detail drawer", async () => {
    const item1 = makeItem({
      work_item_id: "wi_1",
      staged_action: "todo",
      decision_origin: "ai_proposed",
      staged_priority: 1,
    });
    const item2 = makeItem({
      work_item_id: "wi_2",
      item_order: 1,
      staged_action: "none",
      ai_recommendation: "none",
      decision_origin: "none",
      staged_priority: null,
      issue: {
        work_item_id: "wi_2",
        number: 102,
        identifier: "prj_alpha#102",
        title: "Stale feature request",
        body: "Details for 102",
        state: "Backlog",
        priority: 2,
        labels: ["ui"],
        assignees: [],
        revision: "5",
        created_at: "2026-12-01T00:00:00Z",
        updated_at: "2026-12-05T00:00:00Z",
      },
    });
    const initial: TriageSessionResponse = {
      session: makeSession(),
      items: [item1, item2],
    };
    const api = makeMockApi();

    render(
      <TriageSessionView
        organizationId="org_example"
        projectId="prj_alpha"
        projectName="Alpha"
        projects={[
          { id: "prj_alpha", name: "Alpha" },
          { id: "prj_beta", name: "Beta" },
        ]}
        sessions={[initial.session]}
        initialData={initial}
        api={api}
        onBack={vi.fn()}
        onSwitchSession={vi.fn()}
        onNewSession={vi.fn()}
      />,
    );

    // Pre-staged AI-proposed badge is visible without clicking Accept.
    expect(screen.getByTestId("triage-origin-wi_1").textContent).toContain("AI-proposed");
    expect(screen.getByTestId("triage-edited-count").textContent).toContain("0 edited by you");

    // Keyboard: j moves focus to wi_2; k moves back to wi_1.
    fireEvent.keyDown(window, { key: "j" });
    expect(screen.getByTestId("triage-row-wi_2").getAttribute("data-focused")).toBe("true");
    fireEvent.keyDown(window, { key: "k" });
    expect(screen.getByTestId("triage-row-wi_1").getAttribute("data-focused")).toBe("true");

    // Keyboard: b switches wi_1 to Backlog and marks Edited by you.
    fireEvent.keyDown(window, { key: "b" });
    await waitFor(() => expect(screen.getByTestId("triage-origin-wi_1").textContent).toContain("Edited by you"));
    expect(screen.getByTestId("triage-edited-count").textContent).toContain("1 edited by you");

    // Keyboard: x cancels wi_1; t promotes to Todo; p cycles priority; u clears mark.
    fireEvent.keyDown(window, { key: "x" });
    await waitFor(() => expect(screen.getByTestId("triage-action-badge-wi_1").textContent).toContain("Cancel"));
    fireEvent.keyDown(window, { key: "t" });
    await waitFor(() => expect(screen.getByTestId("triage-action-badge-wi_1").textContent).toContain("Promote to Todo"));
    fireEvent.keyDown(window, { key: "p" });
    await waitFor(() => expect(screen.getByTestId("triage-priority-badge-wi_1").textContent).toContain("P2"));

    // Keyboard: m opens transfer popover and allows choosing Beta project.
    fireEvent.keyDown(window, { key: "m" });
    await waitFor(() => expect(screen.getByTestId("triage-transfer-target-prj_beta")).toBeTruthy());
    fireEvent.click(screen.getByTestId("triage-transfer-target-prj_beta"));
    await waitFor(() => expect(screen.getByTestId("triage-action-badge-wi_1").textContent).toContain("Beta"));

    // Keyboard: Enter opens slide-over detail drawer.
    fireEvent.keyDown(window, { key: "Enter" });
    await waitFor(() => expect(screen.getByTestId("triage-detail-drawer")).toBeTruthy());
    expect(screen.getByTestId("triage-detail-drawer").textContent).toContain("Retry jitter overflows.");

    // Clear mark with u.
    fireEvent.keyDown(window, { key: "Escape" });
    fireEvent.keyDown(window, { key: "u" });
    await waitFor(() => expect(screen.queryByTestId("triage-action-badge-wi_1")).toBeNull());

    // Clear Bucket Marks button calls clearBucket.
    fireEvent.keyDown(window, { key: "t" });
    await waitFor(() => expect((screen.getByTestId("triage-clear-bucket-marks") as HTMLButtonElement).disabled).toBe(false));
    fireEvent.click(screen.getByTestId("triage-clear-bucket-marks"));
    await waitFor(() => expect(api.clearBucket).toHaveBeenCalledWith("prj_alpha", "ts_123", "ready"));
  });

  it("displays partial error pill and runs Refresh & Retry Failed", async () => {
    const failedItem = makeItem({
      work_item_id: "wi_err",
      staged_action: "cancel",
      decision_origin: "user_edited",
      last_error_code: "revision_conflict",
      last_error_message: "Item changed since load",
    });
    const initial: TriageSessionResponse = {
      session: makeSession({ total_items: 1, pending_items: 1, failed_items: 1 }),
      items: [failedItem],
    };
    const refreshed: TriageSessionResponse = {
      session: makeSession({ total_items: 1, pending_items: 1, failed_items: 1 }),
      items: [makeItem({ ...failedItem, issue: { ...failedItem.issue!, revision: "4" } })],
    };
    const completed: TriageSessionResponse = {
      session: makeSession({ status: "completed", total_items: 1, pending_items: 0, applied_items: 1, failed_items: 0 }),
      items: [{ ...failedItem, applied_at: "2026-12-15T01:00:00Z", last_error_code: "", last_error_message: "" }],
    };
    const getSession = vi.fn().mockResolvedValueOnce(refreshed).mockResolvedValueOnce(completed);
    const applySession = vi.fn().mockResolvedValue({
      session: completed.session,
      succeeded_count: 1,
      failed_count: 0,
      results: [],
    });
    const api = makeMockApi({ getSession, applySession });

    render(
      <TriageSessionView
        organizationId="org_example"
        projectId="prj_alpha"
        projectName="Alpha"
        projects={[{ id: "prj_alpha", name: "Alpha" }]}
        sessions={[initial.session]}
        initialData={initial}
        api={api}
        onBack={vi.fn()}
        onSwitchSession={vi.fn()}
        onNewSession={vi.fn()}
      />,
    );

    expect(screen.getByTestId("triage-partial-error-banner")).toBeTruthy();
    expect(screen.getByTestId("triage-error-pill-wi_err").textContent).toContain("revision_conflict");

    fireEvent.click(screen.getByTestId("triage-retry-failed"));
    await waitFor(() => expect(applySession).toHaveBeenCalledWith(
      "prj_alpha",
      "ts_123",
      expect.objectContaining({
        retry_failed_only: true,
        work_item_ids: ["wi_err"],
        revisions: { wi_err: 4 },
        expected_actions: { wi_err: "cancel" },
      }),
    ));
    await waitFor(() => expect(screen.getByTestId("triage-session-complete")).toBeTruthy());
  });
});

function renderSession(initial: TriageSessionResponse, api: TriageHttpClient) {
  return render(
    <TriageSessionView
      organizationId="org_example"
      projectId="prj_alpha"
      projectName="Alpha"
      projects={[{ id: "prj_alpha", name: "Alpha" }]}
      sessions={[initial.session]}
      initialData={initial}
      api={api}
      onBack={vi.fn()}
      onSwitchSession={vi.fn()}
      onNewSession={vi.fn()}
    />,
  );
}

function named(id: string, number: number, title: string, overrides: Partial<TriageSessionItemView> = {}): TriageSessionItemView {
  const base = makeItem();
  return makeItem({ work_item_id: id, issue: { ...base.issue!, work_item_id: id, number, title }, ...overrides });
}

const tick = (ms: number) => act(async () => { await vi.advanceTimersByTimeAsync(ms); });

describe("TriageSessionView refresh", () => {
  it("shows later batches after the session turns active and keeps the focused issue and open note", async () => {
    vi.useFakeTimers();
    const first = named("wi_1", 101, "First batch");
    const early = named("wi_0", 100, "Second batch", { item_order: -1 });
    const other = named("wi_3", 103, "Third batch", { bucket_key: "later", bucket_label: "Later", bucket_order: 1 });
    const getSession = vi.fn()
      .mockResolvedValueOnce({ session: makeSession({ updated_at: "2026-12-15T00:00:03Z" }), items: [first] })
      .mockResolvedValue({ session: makeSession({ updated_at: "2026-12-15T00:00:06Z" }), items: [early, first, other] });
    const api = makeMockApi({ getSession });
    renderSession({ session: makeSession({ status: "waiting" }), items: [] }, api);

    await tick(3000);
    const note = screen.getByTestId("triage-note-wi_1") as HTMLInputElement;
    fireEvent.change(note, { target: { value: "half-typed" } });
    await tick(3000);

    expect(screen.getByTestId("triage-row-wi_0")).toBeTruthy();
    expect(screen.getByRole("tab", { name: /Later/ })).toBeTruthy();
    expect((screen.getByTestId("triage-note-wi_1") as HTMLInputElement).value).toBe("half-typed");
    expect(screen.getByTestId("triage-row-wi_1").getAttribute("data-focused")).toBe("true");
    fireEvent.keyDown(window, { key: "x" });
    expect(api.updateItemStage).toHaveBeenCalledWith("prj_alpha", "ts_123", "wi_1", expect.objectContaining({ staged_action: "cancel", staged_note: "half-typed" }));
  });

  it("keeps a decision made while a refresh was in flight", async () => {
    vi.useFakeTimers();
    let respond!: (value: TriageSessionResponse) => void;
    const getSession = vi.fn().mockImplementationOnce(() => new Promise((resolve) => { respond = resolve; }));
    const api = makeMockApi({ getSession });
    const initial = { session: makeSession(), items: [makeItem()] };
    renderSession(initial, api);
    await tick(3000);
    expect(getSession).toHaveBeenCalledTimes(1);

    fireEvent.keyDown(window, { key: "x" });
    await tick(0);
    await act(async () => respond({ session: makeSession(), items: [makeItem({ ai_summary: "Refreshed summary" })] }));

    expect(screen.getByText("Refreshed summary")).toBeTruthy();
    expect(screen.getByTestId("triage-action-badge-wi_1").textContent).toContain("Cancel");
  });

  it("slows down when nothing arrives and stops once the session is completed", async () => {
    vi.useFakeTimers();
    const getSession = vi.fn().mockResolvedValue({ session: makeSession(), items: [makeItem()] });
    renderSession({ session: makeSession(), items: [makeItem()] }, makeMockApi({ getSession }));
    await tick(60_000);
    const quiet = getSession.mock.calls.length;
    await tick(15_000);
    expect(getSession.mock.calls.length).toBe(quiet + 1);

    getSession.mockResolvedValue({ session: makeSession({ status: "completed" }), items: [makeItem({ applied_at: "2026-12-15T01:00:00Z" })] });
    await tick(15_000);
    const stopped = getSession.mock.calls.length;
    await tick(60_000);
    expect(getSession.mock.calls.length).toBe(stopped);
  });

  it("refreshes on demand from the header and reports a failure", async () => {
    const getSession = vi.fn()
      .mockResolvedValueOnce({ session: makeSession(), items: [makeItem(), named("wi_2", 102, "Arrived later", { item_order: 1 })] })
      .mockRejectedValueOnce(new Error("Hub unavailable"));
    renderSession({ session: makeSession(), items: [makeItem()] }, makeMockApi({ getSession }));
    fireEvent.click(screen.getByRole("button", { name: "Refresh triage session" }));
    expect(await screen.findByText("Arrived later")).toBeTruthy();
    fireEvent.click(screen.getByRole("button", { name: "Refresh triage session" }));
    expect((await screen.findByRole("alert")).textContent).toContain("Hub unavailable");
  });
});

describe("TriageSessionView buckets", () => {
  const items = [
    named("wi_1", 101, "Ready one"),
    named("wi_2", 102, "Ready two", { item_order: 1, staged_action: "none", decision_origin: "none" }),
    named("wi_3", 103, "Stale one", { bucket_key: "stale", bucket_label: "Stale requests", bucket_order: 1, staged_action: "cancel" }),
  ];

  it("lists every bucket with pending and decided counts and labels bucket actions", () => {
    renderSession({ session: makeSession(), items }, makeMockApi());
    const rail = screen.getByRole("tablist", { name: "Triage buckets" });
    expect(rail.getAttribute("aria-orientation")).toBe("vertical");
    const ready = within(rail).getByRole("tab", { name: /Ready to Ship/ });
    expect(ready.getAttribute("aria-selected")).toBe("true");
    expect(ready.textContent).toContain("2 pending");
    expect(ready.textContent).toContain("1 of 2 decided");
    expect(within(rail).getByRole("tab", { name: /Stale requests/ }).textContent).toContain("1 of 1 decided");
    expect(screen.getByRole("button", { name: "Clear Bucket Marks" })).toBeTruthy();
    expect(screen.getByRole("button", { name: "Apply Bucket (1)" })).toBeTruthy();
    expect(screen.getByRole("button", { name: "Apply All Decided (2)" })).toBeTruthy();
  });

  it("moves between buckets with brackets and leaves Enter to a focused button", async () => {
    renderSession({ session: makeSession(), items }, makeMockApi());
    fireEvent.keyDown(window, { key: "]" });
    expect(await screen.findByText("Stale one")).toBeTruthy();
    expect(screen.queryByText("Ready one")).toBeNull();
    fireEvent.keyDown(window, { key: "[" });
    expect(await screen.findByText("Ready one")).toBeTruthy();
    fireEvent.keyDown(screen.getByTestId("triage-btn-todo-wi_1"), { key: "Enter" });
    expect(screen.queryByTestId("triage-detail-drawer")).toBeNull();
  });
});

class Source extends EventTarget {
  static instances: Source[] = [];
  readyState = 1;
  close = vi.fn();
  constructor(readonly url: string) { super(); Source.instances.push(this); }
  emit(type: string, entityId: string, id: number) {
    this.dispatchEvent(new MessageEvent(type, { data: JSON.stringify({ entity_id: entityId, entity_revision: id }), lastEventId: String(id) }));
  }
}

describe("TriageSessionView issues moved elsewhere", () => {
  const decided = named("wi_1", 101, "Moved on the board");
  const open = named("wi_2", 102, "Still in Backlog", { item_order: 1 });
  const left = (item: TriageSessionItemView): TriageSessionItemView => ({ ...item, left_backlog: true, issue: { ...item.issue!, state: "Todo" } });

  it("drops an issue as soon as the board's event arrives and says where it went", async () => {
    vi.useFakeTimers();
    Source.instances = [];
    vi.stubGlobal("EventSource", Source);
    const getSession = vi.fn().mockResolvedValue({ session: makeSession(), items: [left(decided), open] });
    const initial = { session: makeSession(), items: [decided, open] };
    render(
      <TriageSessionView organizationId="org_example" projectId="prj_alpha" projectName="Alpha" projects={[]} sessions={[]} initialData={initial}
        api={makeMockApi({ getSession })} events={{ eventsUrl: () => "/events" }} onBack={vi.fn()} onSwitchSession={vi.fn()} onNewSession={vi.fn()} />,
    );
    const source = Source.instances[0]!;
    act(() => source.emit("work_item", "wi_unrelated", 1));
    await tick(500);
    expect(getSession).not.toHaveBeenCalled();

    act(() => { source.emit("work_item", "wi_1", 2); source.emit("work_item", "wi_2", 3); });
    await tick(500);
    expect(getSession).toHaveBeenCalledTimes(1);
    expect(screen.queryByTestId("triage-row-wi_1")).toBeNull();
    expect(screen.getByTestId("triage-row-wi_2")).toBeTruthy();
    expect(screen.getByTestId("triage-moved-notice").textContent).toContain("#101 (Todo)");
    expect(screen.getByRole("button", { name: "Apply All Decided (1)" })).toBeTruthy();
    vi.unstubAllGlobals();
  });

  it("finishes the session when every issue was moved elsewhere", () => {
    renderSession({ session: makeSession(), items: [left(decided), left(open)] }, makeMockApi());
    expect(screen.getByTestId("triage-session-complete").textContent).toContain("2 issues left Backlog outside this session");
  });
});

describe("TriageSessionView chunked apply", () => {
  function makeBulkItems(count: number): TriageSessionItemView[] {
    return Array.from({ length: count }, (_, idx) =>
      named(`wi_${idx + 1}`, idx + 1, `Backlog item ${idx + 1}`, {
        item_order: idx,
        staged_action: "todo",
        decision_origin: "ai_proposed",
      }),
    );
  }

  it("chunks 78 items into sequential batches of at most 25 with unique request IDs and incremental progress", async () => {
    const bulkItems = makeBulkItems(78);
    const initial: TriageSessionResponse = {
      session: makeSession({ total_items: 78, pending_items: 78, decided_items: 78 }),
      items: bulkItems,
    };
    const completed: TriageSessionResponse = {
      session: makeSession({ status: "completed", total_items: 78, pending_items: 0, applied_items: 78, decided_items: 0 }),
      items: bulkItems.map((item) => ({ ...item, applied_at: "2026-12-15T01:00:00Z" })),
    };

    let tornDown = false;
    const resolvers: Array<(res: TriageApplyResponse) => void> = [];
    const rejectors: Array<(err: Error) => void> = [];
    const receivedInputs: ApplyTriageInput[] = [];
    const applySession = vi.fn().mockImplementation(
      (_prj: string, _sid: string, input: ApplyTriageInput) => {
        if (tornDown) {
          return Promise.reject(new Error("test teardown"));
        }
        return new Promise<TriageApplyResponse>((resolve, reject) => {
          receivedInputs.push(input);
          resolvers.push(resolve);
          rejectors.push(reject);
        });
      },
    );
    releaseBarriers.push(() => {
      tornDown = true;
      for (const reject of rejectors) {
        reject(new Error("test teardown"));
      }
    });
    const getSession = vi.fn().mockResolvedValue(completed);
    const onApplied = vi.fn();
    const api = makeMockApi({ applySession, getSession });

    render(
      <TriageSessionView
        organizationId="org_example"
        projectId="prj_alpha"
        projectName="Alpha"
        projects={[{ id: "prj_alpha", name: "Alpha" }]}
        sessions={[initial.session]}
        initialData={initial}
        api={api}
        onBack={vi.fn()}
        onSwitchSession={vi.fn()}
        onNewSession={vi.fn()}
        onApplied={onApplied}
      />,
    );

    fireEvent.click(screen.getByTestId("triage-apply-bucket"));

    // Chunks execute sequentially: only chunk 1 is in flight initially.
    await waitFor(() => expect(applySession).toHaveBeenCalledTimes(1));
    expect(screen.getByTestId("triage-applying-banner").textContent).toContain("0 of 78");
    expect(screen.getByTestId("triage-applying-banner").textContent).toContain("batch 1 of 4");

    const expectedChunks = [
      { size: TRIAGE_APPLY_BATCH_SIZE, succeeded: 23, failed: 2, wantBanner: "25 of 78 · batch 2 of 4 · 23 applied, 2 failed" },
      { size: TRIAGE_APPLY_BATCH_SIZE, succeeded: 24, failed: 1, wantBanner: "50 of 78 · batch 3 of 4 · 47 applied, 3 failed" },
      { size: TRIAGE_APPLY_BATCH_SIZE, succeeded: 25, failed: 0, wantBanner: "75 of 78 · batch 4 of 4 · 72 applied, 3 failed" },
      { size: 3, succeeded: 2, failed: 1, wantBanner: "" },
    ];
    for (let i = 0; i < expectedChunks.length; i++) {
      await waitFor(() => expect(resolvers.length).toBe(i + 1));
      const { size: chunkCount, succeeded, failed, wantBanner } = expectedChunks[i]!;
      expect(receivedInputs[i]!.work_item_ids).toHaveLength(chunkCount);
      expect(Object.keys(receivedInputs[i]!.revisions ?? {})).toHaveLength(chunkCount);
      expect(Object.keys(receivedInputs[i]!.expected_actions ?? {})).toHaveLength(chunkCount);
      const chunkIds = receivedInputs[i]!.work_item_ids ?? [];
      await act(async () => {
        resolvers[i]!({
          session: makeSession({ total_items: 78, pending_items: 78 - (i + 1) * 25 }),
          succeeded_count: succeeded,
          failed_count: failed,
          results: chunkIds.map((id, idx) =>
            idx < succeeded
              ? { work_item_id: id, action: "todo", status: "ok" }
              : {
                  work_item_id: id,
                  action: "todo",
                  status: "error",
                  error: { code: "stale_revision", message: "Issue changed since review" },
                },
          ),
        });
      });
      if (wantBanner) {
        await waitFor(() =>
          expect(screen.getByTestId("triage-applying-banner").textContent).toContain(wantBanner),
        );
      }
    }

    await waitFor(() => expect(screen.getByTestId("triage-session-complete")).toBeTruthy());
    expect(applySession).toHaveBeenCalledTimes(4);
    expect(getSession).toHaveBeenCalledTimes(1);
    expect(onApplied).toHaveBeenCalledTimes(1);

    const requestIds = new Set(receivedInputs.map((input) => input.request_id));
    expect(requestIds.size).toBe(4);
    expect(receivedInputs.flatMap((input) => input.work_item_ids ?? [])).toEqual(
      bulkItems.map((item) => item.work_item_id),
    );
  });

  it("handles a mid-batch failure by refreshing applied items, reporting remaining count, and retrying only remaining items", async () => {
    const bulkItems = makeBulkItems(78);
    const initial: TriageSessionResponse = {
      session: makeSession({ total_items: 78, pending_items: 78, decided_items: 78 }),
      items: bulkItems,
    };
    const afterPartial: TriageSessionResponse = {
      session: makeSession({ total_items: 78, pending_items: 28, applied_items: 50, decided_items: 28 }),
      items: bulkItems.map((item, idx) =>
        idx < 50 ? { ...item, applied_at: "2026-12-15T01:00:00Z" } : item,
      ),
    };
    const completed: TriageSessionResponse = {
      session: makeSession({ status: "completed", total_items: 78, pending_items: 0, applied_items: 78, decided_items: 0 }),
      items: bulkItems.map((item) => ({ ...item, applied_at: "2026-12-15T01:05:00Z" })),
    };

    let callIndex = 0;
    const applySession = vi.fn().mockImplementation(async (_prj: string, _sid: string, input: ApplyTriageInput) => {
      callIndex++;
      if (callIndex === 3) {
        throw new Error("Hub database temporarily unavailable");
      }
      const count = input.work_item_ids?.length ?? 0;
      return {
        session: makeSession(),
        succeeded_count: count,
        failed_count: 0,
        results: [],
      };
    });
    const getSession = vi.fn()
      .mockResolvedValueOnce(afterPartial)
      .mockResolvedValueOnce(completed);
    const api = makeMockApi({ applySession, getSession });

    renderSession(initial, api);
    fireEvent.click(screen.getByTestId("triage-apply-all"));

    const alert = await screen.findByRole("alert");
    expect(alert.textContent).toContain("Applied 50 of 78 items");
    expect(alert.textContent).toContain("28 remaining");
    expect(alert.textContent).toContain("Hub database temporarily unavailable");
    expect(applySession).toHaveBeenCalledTimes(3);
    expect(screen.getByTestId("triage-apply-all").textContent).toContain("Apply All Decided (28)");

    // Retry applies only the remaining 28 items in 2 chunks (25 + 3).
    fireEvent.click(screen.getByTestId("triage-apply-all"));
    await waitFor(() => expect(screen.getByTestId("triage-session-complete")).toBeTruthy());
    expect(applySession).toHaveBeenCalledTimes(5);
    const retryChunk1 = (applySession.mock.calls[3]![2] as ApplyTriageInput).work_item_ids ?? [];
    const retryChunk2 = (applySession.mock.calls[4]![2] as ApplyTriageInput).work_item_ids ?? [];
    expect(retryChunk1).toHaveLength(25);
    expect(retryChunk2).toHaveLength(3);
    expect([...retryChunk1, ...retryChunk2]).toEqual(
      bulkItems.slice(50).map((item) => item.work_item_id),
    );
  });

  it("reconciles acknowledged chunk outcomes locally when recovery refresh also fails after earlier item-level failures", async () => {
    const bulkItems = makeBulkItems(78);
    const initial: TriageSessionResponse = {
      session: makeSession({ total_items: 78, pending_items: 78, decided_items: 78 }),
      items: bulkItems,
    };
    const completed: TriageSessionResponse = {
      session: makeSession({ status: "completed", total_items: 78, pending_items: 0, applied_items: 78, decided_items: 0 }),
      items: bulkItems.map((item) => ({ ...item, applied_at: "2026-12-15T01:05:00Z" })),
    };

    const chunk1FailedIds = [bulkItems[23]!.work_item_id, bulkItems[24]!.work_item_id];
    const chunk2FailedIds = [bulkItems[49]!.work_item_id];
    const earlierFailedSet = new Set([...chunk1FailedIds, ...chunk2FailedIds]);

    let callIndex = 0;
    const applySession = vi.fn().mockImplementation(async (_prj: string, _sid: string, input: ApplyTriageInput) => {
      callIndex++;
      const ids = input.work_item_ids ?? [];
      if (callIndex === 1) {
        return {
          session: makeSession({ total_items: 78, pending_items: 55, applied_items: 23, decided_items: 55, failed_items: 2 }),
          succeeded_count: 23,
          failed_count: 2,
          results: ids.map((id) =>
            earlierFailedSet.has(id)
              ? { work_item_id: id, action: "todo", status: "error", error: { code: "stale_revision", message: "Stale revision" } }
              : { work_item_id: id, action: "todo", status: "ok" },
          ),
        };
      }
      if (callIndex === 2) {
        return {
          session: makeSession({ total_items: 78, pending_items: 31, applied_items: 47, decided_items: 31, failed_items: 3 }),
          succeeded_count: 24,
          failed_count: 1,
          results: ids.map((id) =>
            earlierFailedSet.has(id)
              ? { work_item_id: id, action: "todo", status: "error", error: { code: "stale_revision", message: "Stale revision" } }
              : { work_item_id: id, action: "todo", status: "ok" },
          ),
        };
      }
      if (callIndex === 3) {
        throw new Error("Hub database temporarily unavailable");
      }
      return {
        session: makeSession(),
        succeeded_count: ids.length,
        failed_count: 0,
        results: ids.map((id) => ({ work_item_id: id, action: "todo", status: "ok" })),
      };
    });
    const getSession = vi.fn()
      .mockRejectedValueOnce(new Error("Session refresh failed"))
      .mockResolvedValueOnce(completed);
    const api = makeMockApi({ applySession, getSession });

    renderSession(initial, api);
    fireEvent.click(screen.getByTestId("triage-apply-all"));

    const alerts = await screen.findAllByRole("alert");
    const errorAlert = alerts.find((el) => el.textContent?.includes("Hub database temporarily unavailable"));
    expect(errorAlert).toBeTruthy();
    expect(errorAlert?.textContent).toContain("Applied 47 of 78 items");
    expect(errorAlert?.textContent).toContain("31 remaining");
    expect(errorAlert?.textContent).toContain("Hub database temporarily unavailable");
    expect(screen.getByTestId("triage-apply-all").textContent).toContain("Apply All Decided (31)");

    // Retry sends only the 3 earlier failed items + 28 unattempted items (31 total), excluding all 47 acknowledged successes.
    fireEvent.click(screen.getByTestId("triage-apply-all"));
    await waitFor(() => expect(screen.getByTestId("triage-session-complete")).toBeTruthy());
    expect(applySession).toHaveBeenCalledTimes(5);
    const retryChunk1 = (applySession.mock.calls[3]![2] as ApplyTriageInput).work_item_ids ?? [];
    const retryChunk2 = (applySession.mock.calls[4]![2] as ApplyTriageInput).work_item_ids ?? [];
    expect(retryChunk1).toHaveLength(25);
    expect(retryChunk2).toHaveLength(6);
    const expectedRemaining = [
      ...chunk1FailedIds,
      ...chunk2FailedIds,
      ...bulkItems.slice(50).map((item) => item.work_item_id),
    ];
    expect([...retryChunk1, ...retryChunk2]).toEqual(expectedRemaining);
  });
});
