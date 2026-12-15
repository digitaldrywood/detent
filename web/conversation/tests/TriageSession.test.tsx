// @vitest-environment jsdom
import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";

import {
  buildLocalAITriagePrompt,
  canAccessBacklogTriage,
  type TriageHttpClient,
  type TriageSession,
  type TriageSessionItemView,
  type TriageSessionResponse,
} from "../src/app/work/lib/triageHttp.ts";
import { TriageLauncherDialog } from "../src/app/work/components/TriageLauncherDialog.tsx";
import { TriageSessionView } from "../src/app/work/components/TriageSessionView.tsx";

afterEach(() => {
  cleanup();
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
  it("renders AI-proposed vs Edited by you badges, handles keyboard shortcuts, Clear Tab Marks, and detail drawer", async () => {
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

    // Clear Tab Marks button calls clearBucket.
    fireEvent.keyDown(window, { key: "t" });
    await waitFor(() => expect((screen.getByTestId("triage-clear-tab-marks") as HTMLButtonElement).disabled).toBe(false));
    fireEvent.click(screen.getByTestId("triage-clear-tab-marks"));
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
