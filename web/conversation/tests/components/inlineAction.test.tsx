// @vitest-environment jsdom
import { cleanup, fireEvent, render, screen, within } from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";
import { readActionResults } from "../../src/app/adapters/timelineEntries.ts";
import { InlineActionCard } from "../../src/app/components/InlineActionCard.tsx";
import { Timeline } from "../../src/app/components/Timeline.tsx";
import { assistantMessage, detail } from "./builders.ts";

vi.mock("../../src/app/client.ts", () => ({
  useClient: () => ({ bootstrap: { actor: { principal_id: "tier-admin" }, api_base: "/api/v2", csrf_token: "csrf" } }),
}));

afterEach(() => {
  cleanup();
  localStorage.clear();
  vi.unstubAllGlobals();
});

it.each(["set_runner_tier", "set_sprite_pool", "convert_runner_scope", "promote_sprites_token"])("requires explicit approval for %s regardless of localStorage", async (kind) => {
  localStorage.setItem("detent:chat-confirmation:tier-admin", "off");
  const submit = vi.fn().mockResolvedValue({ ok: true });
  vi.stubGlobal("fetch", submit);
  const action = { kind, request_id: "access-change", project_id: "prj_test", arguments: { runner_id: "runner_test", isolation_tier: "native-trusted", expected_revision: 1 } };
  render(<InlineActionCard proposal={{ action, conversation_id: "conv_test" }} text="Full access lets agents use this machine's files, credentials and network." />);
  expect(submit).not.toHaveBeenCalled();
  expect(screen.queryByRole("checkbox")).toBeNull();
  fireEvent.click(screen.getByRole("button", { name: "Approve" }));
  await screen.findByText("Change completed.");
  expect(submit).toHaveBeenCalledTimes(1);
  expect(submit).toHaveBeenCalledWith("/api/v2/projects/prj_test/conversations/conv_test/actions", expect.objectContaining({ body: JSON.stringify({ ...action, status: "approved" }) }));
  expect(localStorage.getItem("detent:chat-confirmation:tier-admin:access-change")).toBeNull();
});

it("records cancellation through the Hub action owner without executing the change", async () => {
  localStorage.setItem("detent:chat-confirmation:tier-admin", "off");
  const submit = vi.fn().mockResolvedValue({ ok: true });
  vi.stubGlobal("fetch", submit);
  const action = { kind: "set_runner_tier", request_id: "cancel", project_id: "prj_test" };
  render(<InlineActionCard proposal={{ action, conversation_id: "conv_test" }} text="Change runner access" />);
  fireEvent.click(screen.getByRole("button", { name: "Cancel" }));
  await screen.findByText("Cancelled.");
  expect(submit).toHaveBeenCalledTimes(1);
  expect(submit).toHaveBeenCalledWith(
    "/api/v2/projects/prj_test/conversations/conv_test/actions",
    expect.objectContaining({
      method: "POST",
      body: JSON.stringify({ ...action, status: "rejected" }),
    }),
  );
  expect(localStorage.getItem("detent:chat-confirmation:tier-admin:cancel")).toBeNull();
});

it.each(["edit_item", "update_project_integration", "approve_project_policy", "apply_local_project_policy"])("does not auto-submit %s from browser-local storage", async (kind) => {
  localStorage.setItem("detent:chat-confirmation:tier-admin", "off");
  const submit = vi.fn().mockResolvedValue({ ok: true });
  vi.stubGlobal("fetch", submit);
  render(<InlineActionCard proposal={{ action: { kind, request_id: "ordinary", project_id: "prj_test" }, conversation_id: "conv_test" }} text="Edit issue" />);
  expect(submit).not.toHaveBeenCalled();
  expect(screen.queryByRole("checkbox")).toBeNull();
  fireEvent.click(screen.getByRole("button", { name: "Approve" }));
  await screen.findByText("Change completed.");
  expect(submit).toHaveBeenCalledTimes(1);
});

it("shows the workflow refusal for HTTP 409", async () => {
  const message = "Project configuration changed; request a fresh proposal";
  const submit = vi.fn().mockResolvedValue({ ok: false, status: 409, json: async () => ({ message }) });
  vi.stubGlobal("fetch", submit);
  render(<InlineActionCard proposal={{ action: { kind: "approve_project_policy", request_id: "workflow", project_id: "prj_test" }, conversation_id: "conv_test" }} text="github_pull_request: false → true" />);
  expect(submit).not.toHaveBeenCalled();
  fireEvent.click(screen.getByRole("button", { name: "Approve" }));
  expect((await screen.findByRole("alert")).textContent).toBe(`${message} (409).`);
  expect(screen.queryByRole("button", { name: "Approve" })).toBeNull();
});

it("keeps HTTP 403 refusal aligned with a reloaded second client when no Hub decision was recorded", async () => {
  const message = "Project-management access is required";
  const proposal = { id: "workflow_403", request_id: "workflow_403", kind: "approve_project_policy", project_id: "prj_test" };
  const proposalMessage = assistantMessage({
    id: "msg_prop_403",
    seq: 1,
    turn_id: "turn_1",
    kind: "status",
    text: "github_pull_request: false → true",
    data: { operator_action: { action: proposal, conversation_id: "conv_test" } },
  });
  const submit = vi.fn().mockImplementation((url: string, init?: RequestInit) => {
    if (init?.method === "POST" && url === "/api/v2/projects/prj_test/conversations/conv_test/actions") {
      return Promise.resolve({ ok: false, status: 403, json: async () => ({ message }) });
    }
    if (init?.method === "GET" && url === "/api/v2/projects/prj_test/conversations/conv_test") {
      return Promise.resolve({ ok: true, status: 200, json: async () => ({ messages: [proposalMessage] }) });
    }
    throw new Error(`unexpected fetch ${init?.method ?? "GET"} ${url}`);
  });
  vi.stubGlobal("fetch", submit);

  render(
    <div data-testid="client-1">
      <Timeline detail={detail({ messages: [proposalMessage] })} onLoadOlder={vi.fn()} onRetry={vi.fn()} onDismiss={vi.fn()} />
    </div>,
  );
  const card1 = within(screen.getByTestId("client-1")).getByTestId("operator-action-card");
  expect(submit).not.toHaveBeenCalled();
  fireEvent.click(within(card1).getByRole("button", { name: "Approve" }));
  expect((await within(card1).findByRole("alert")).textContent).toBe(`${message} (403).`);
  expect(within(card1).queryByText("Change failed. Request a fresh proposal.")).toBeNull();
  expect(within(card1).queryByRole("status")).toBeNull();
  expect(within(card1).getByRole("button", { name: "Approve" })).toBeTruthy();
  expect(within(card1).getByRole("button", { name: "Cancel" })).toBeTruthy();

  localStorage.clear();
  const client2SnapshotResponse = await fetch("/api/v2/projects/prj_test/conversations/conv_test", {
    method: "GET",
    credentials: "same-origin",
  });
  const client2Snapshot = await client2SnapshotResponse.json() as { messages: (typeof proposalMessage)[] };
  render(
    <div data-testid="client-2">
      <Timeline detail={detail({ messages: client2Snapshot.messages })} onLoadOlder={vi.fn()} onRetry={vi.fn()} onDismiss={vi.fn()} />
    </div>,
  );
  const card2 = within(screen.getByTestId("client-2")).getByTestId("operator-action-card");
  expect(within(card2).queryByText("Change failed. Request a fresh proposal.")).toBeNull();
  expect(within(card2).queryByRole("status")).toBeNull();
  expect(within(card2).getByRole("button", { name: "Approve" })).toBeTruthy();
  expect(within(card2).getByRole("button", { name: "Cancel" })).toBeTruthy();
});

it("shows an error and does not mark cancelled when Hub cancellation fails", async () => {
  const submit = vi.fn().mockResolvedValue({ ok: false, status: 409, json: async () => ({ message: "This proposed change already completed" }) });
  vi.stubGlobal("fetch", submit);
  render(<InlineActionCard proposal={{ action: { kind: "edit_item", request_id: "race", project_id: "prj_test" }, conversation_id: "conv_test" }} text="Edit issue" />);
  fireEvent.click(screen.getByRole("button", { name: "Cancel" }));
  expect((await screen.findByRole("alert")).textContent).toBe("This proposed change already completed (409).");
  expect(screen.getByRole("status").textContent).toBe("Status could not be confirmed.");
  expect(screen.getByRole("button", { name: "Check status" })).toBeTruthy();
});

it.each([
  { decision: "cancel" as const, hubStatus: "rejected", delivery: "rejected" as const, kind: "text" as const, wantDurable: "cancelled" as const, wantStatus: "Cancelled.", postStatus: 200 },
  { decision: "approve" as const, hubStatus: "succeeded", delivery: "completed" as const, kind: "text" as const, wantDurable: "completed" as const, wantStatus: "Change completed.", postStatus: 200 },
  { decision: "pending" as const, hubStatus: "pending", delivery: "sending" as const, kind: "status" as const, wantDurable: "running" as const, wantStatus: "Applying change…", postStatus: 200 },
  { decision: "failed" as const, hubStatus: "failed", delivery: "failed" as const, kind: "status" as const, wantDurable: "failed" as const, wantStatus: "Change failed. Request a fresh proposal.", postStatus: 500 },
  { decision: "refused_422" as const, hubStatus: "failed", delivery: "failed" as const, kind: "status" as const, wantDurable: "failed" as const, wantStatus: "Change failed. Request a fresh proposal.", postStatus: 422 },
])("restores Hub $decision state in a second client with empty storage while allowing another proposal to execute", async ({ decision, hubStatus, delivery, kind, wantDurable, wantStatus, postStatus }) => {
  let resolvePending: (() => void) | undefined;
  let postCount = 0;
  const firstProposal = { id: "req_first", request_id: "req_first", kind: "edit_item", project_id: "prj_test", title: "First edit" };
  const secondProposal = { id: "req_second", request_id: "req_second", kind: "edit_item", project_id: "prj_test", title: "Second edit" };
  const initialMessages = [
    assistantMessage({ id: "msg_prop_1", seq: 1, turn_id: "turn_1", kind: "status", text: "First edit proposal", data: { operator_action: { action: firstProposal, conversation_id: "conv_test" } } }),
    assistantMessage({ id: "msg_prop_2", seq: 2, turn_id: "turn_2", kind: "status", text: "Second edit proposal", data: { operator_action: { action: secondProposal, conversation_id: "conv_test" } } }),
  ];
  const afterDecisionMessages = [
    ...initialMessages,
    assistantMessage({
      id: "msg_res_1",
      seq: 3,
      kind,
      delivery,
      text: `First edit: ${hubStatus}.`,
      data: { operator_action_result: "req_first", operator_action_status: hubStatus },
    }),
  ];
  const submit = vi.fn().mockImplementation((_url: string, init?: RequestInit) => {
    if (init?.method === "GET") {
      return Promise.resolve({
        ok: true,
        status: 200,
        json: async () => ({ messages: afterDecisionMessages }),
      });
    }
    postCount++;
    if (decision === "pending" && resolvePending === undefined) {
      return new Promise((resolve) => {
        resolvePending = () => { resolve({ ok: true }); };
      });
    }
    if (postStatus !== 200 && postCount === 1) {
      return Promise.resolve({
        ok: false,
        status: postStatus,
        json: async () => ({ message: postStatus === 422 ? "Work item is leased; workflow change refused" : "The change could not be applied" }),
      });
    }
    return Promise.resolve({ ok: true });
  });
  vi.stubGlobal("fetch", submit);

  try {
    // Client 1 opens both proposals and drives the first into cancel, approve, pending, or failed state.
    const firstClient = render(
      <Timeline detail={detail({ messages: initialMessages })} onLoadOlder={vi.fn()} onRetry={vi.fn()} onDismiss={vi.fn()} />,
    );
    const cardsClient1 = screen.getAllByTestId("operator-action-card");
    expect(cardsClient1).toHaveLength(2);
    fireEvent.click(within(cardsClient1[0]!).getByRole("button", { name: decision === "cancel" ? "Cancel" : "Approve" }));
    await within(cardsClient1[0]!).findByText(wantStatus);
    expect(within(cardsClient1[0]!).queryByRole("button", { name: "Approve" })).toBeNull();
    expect(within(cardsClient1[0]!).queryByRole("button", { name: "Cancel" })).toBeNull();
    expect(postCount).toBe(1);
    firstClient.unmount();

    // Client 2 reloads with completely empty localStorage and receives the Hub's durable decision message.
    localStorage.clear();
    expect(readActionResults(afterDecisionMessages).get("req_first")).toBe(wantDurable);

    render(
      <Timeline detail={detail({ messages: afterDecisionMessages })} onLoadOlder={vi.fn()} onRetry={vi.fn()} onDismiss={vi.fn()} />,
    );
    const cardsClient2 = screen.getAllByTestId("operator-action-card");
    expect(cardsClient2).toHaveLength(2);

    // Proposal 1 agrees with Client 1 from Hub state and cannot be submitted again.
    expect(within(cardsClient2[0]!).getByRole("status").textContent).toBe(wantStatus);
    expect(within(cardsClient2[0]!).queryByRole("button", { name: "Approve" })).toBeNull();
    expect(within(cardsClient2[0]!).queryByRole("button", { name: "Cancel" })).toBeNull();

    // Proposal 2 is separately authorized and can still execute.
    fireEvent.click(within(cardsClient2[1]!).getByRole("button", { name: "Approve" }));
    await within(cardsClient2[1]!).findByText("Change completed.");
    expect(postCount).toBe(2);
    expect(submit).toHaveBeenLastCalledWith(
      "/api/v2/projects/prj_test/conversations/conv_test/actions",
      expect.objectContaining({ body: JSON.stringify({ ...secondProposal, status: "approved" }) }),
    );
  } finally {
    resolvePending?.();
  }
});

it.each([
  { mode: "publication_error_after_pending_claim" as const, deliverPendingBeforeFailure: true, firstReadPending: false, trigger: "none" as const },
  { mode: "network_error_after_commit" as const, deliverPendingBeforeFailure: false, firstReadPending: false, trigger: "none" as const },
  { mode: "delayed_fallback_receipt_after_pending_read_button" as const, deliverPendingBeforeFailure: true, firstReadPending: true, trigger: "button" as const },
  { mode: "delayed_fallback_receipt_after_pending_read_online" as const, deliverPendingBeforeFailure: true, firstReadPending: true, trigger: "online" as const },
])("reconciles a still-mounted card and a second empty-storage client to completion after $mode with one mutation and no second approval POST", async ({ mode, deliverPendingBeforeFailure, firstReadPending, trigger }) => {
  const proposal = { id: "req_interrupted", request_id: "req_interrupted", kind: "set_sprite_pool", project_id: "prj_test", title: "Set sprite pool" };
  const proposalMessage = assistantMessage({
    id: "msg_prop_interrupted",
    seq: 1,
    turn_id: "turn_1",
    kind: "status",
    text: "Set sprite pool proposal",
    data: { operator_action: { action: proposal, conversation_id: "conv_test" } },
  });
  const pendingClaimMessage = assistantMessage({
    id: "msg_res_interrupted",
    seq: 2,
    kind: "status",
    delivery: "sending",
    text: "Set sprite pool: pending.",
    data: { operator_action_result: "req_interrupted", operator_action_status: "pending" },
  });
  const completedMessage = assistantMessage({
    id: "msg_res_interrupted",
    seq: 2,
    kind: "text",
    delivery: "completed",
    text: "Set sprite pool: succeeded.",
    data: { operator_action_result: "req_interrupted", operator_action_status: "succeeded" },
  });

  let mutations = 0;
  let approvalPosts = 0;
  let conversationReads = 0;
  let resolveInterruptedPost: (() => void) | undefined;
  let hubMessages = [proposalMessage];

  const fetchMock = vi.fn().mockImplementation((url: string, init?: RequestInit) => {
    if (init?.method === "POST" && url === "/api/v2/projects/prj_test/conversations/conv_test/actions") {
      approvalPosts++;
      mutations++;
      hubMessages = firstReadPending ? [proposalMessage, pendingClaimMessage] : [proposalMessage, completedMessage];
      if (mode !== "network_error_after_commit") {
        return new Promise((resolve) => {
          resolveInterruptedPost = () => {
            resolve({
              ok: false,
              status: 500,
              json: async () => ({ message: "Completion publication interrupted" }),
            });
          };
        });
      }
      return Promise.reject(new Error("connection reset during response"));
    }
    if (init?.method === "GET" && url === "/api/v2/projects/prj_test/conversations/conv_test") {
      conversationReads++;
      expect(init.credentials).toBe("same-origin");
      return Promise.resolve({
        ok: true,
        status: 200,
        json: async () => ({ messages: hubMessages }),
      });
    }
    throw new Error(`unexpected fetch ${init?.method ?? "GET"} ${url}`);
  });
  vi.stubGlobal("fetch", fetchMock);

  try {
    // Client 1 stays mounted throughout the interrupted submission and reconciliation.
    const client1 = render(
      <div data-testid="client-1">
        <Timeline detail={detail({ messages: [proposalMessage] })} onLoadOlder={vi.fn()} onRetry={vi.fn()} onDismiss={vi.fn()} />
      </div>,
    );
    const card1 = within(screen.getByTestId("client-1")).getByTestId("operator-action-card");
    fireEvent.click(within(card1).getByRole("button", { name: "Approve" }));

    if (deliverPendingBeforeFailure) {
      // Simulate SSE delivering the pending claim before the interrupted POST returns 500.
      client1.rerender(
        <div data-testid="client-1">
          <Timeline detail={detail({ messages: [proposalMessage, pendingClaimMessage] })} onLoadOlder={vi.fn()} onRetry={vi.fn()} onDismiss={vi.fn()} />
        </div>,
      );
      expect(within(card1).getByRole("status").textContent).toBe("Applying change…");
      resolveInterruptedPost?.();
    }

    if (firstReadPending) {
      // First reconciliation GET returns pending: card keeps read-only recovery available.
      expect((await within(card1).findByRole("alert")).textContent).toBe("Completion publication interrupted (500).");
      expect(within(card1).getByRole("status").textContent).toBe("Applying change…");
      expect(within(card1).getByRole("button", { name: "Check status" })).toBeTruthy();
      expect(within(card1).queryByRole("button", { name: "Approve" })).toBeNull();
      expect(within(card1).queryByRole("button", { name: "Cancel" })).toBeNull();
      expect(conversationReads).toBe(1);

      // Fallback receipt becomes durable on the Hub afterward without emitting a terminal SSE message.
      hubMessages = [proposalMessage, completedMessage];
      if (trigger === "button") {
        fireEvent.click(within(card1).getByRole("button", { name: "Check status" }));
      } else {
        window.dispatchEvent(new Event("online"));
      }
      await within(card1).findByText("Change completed.");
      expect(within(card1).queryByRole("alert")).toBeNull();
      expect(within(card1).queryByRole("button", { name: "Check status" })).toBeNull();
      expect(conversationReads).toBe(2);
    } else {
      await within(card1).findByText("Change completed.");
      expect(within(card1).queryByRole("alert")).toBeNull();
      expect(within(card1).queryByRole("button", { name: "Approve" })).toBeNull();
      expect(within(card1).queryByRole("button", { name: "Cancel" })).toBeNull();
      expect(conversationReads).toBe(1);
    }

    // Client 2 reloads with empty storage from the same authenticated Hub conversation read while Client 1 stays mounted.
    localStorage.clear();
    const client2SnapshotResponse = await fetch("/api/v2/projects/prj_test/conversations/conv_test", {
      method: "GET",
      credentials: "same-origin",
    });
    const client2Snapshot = await client2SnapshotResponse.json() as { messages: typeof hubMessages };
    render(
      <div data-testid="client-2">
        <Timeline detail={detail({ messages: client2Snapshot.messages })} onLoadOlder={vi.fn()} onRetry={vi.fn()} onDismiss={vi.fn()} />
      </div>,
    );

    const card2 = within(screen.getByTestId("client-2")).getByTestId("operator-action-card");
    expect(within(card1).getByRole("status").textContent).toBe("Change completed.");
    expect(within(card2).getByRole("status").textContent).toBe("Change completed.");
    expect(within(card2).queryByRole("button", { name: "Approve" })).toBeNull();
    expect(within(card2).queryByRole("button", { name: "Cancel" })).toBeNull();
    expect(mutations).toBe(1);
    expect(approvalPosts).toBe(1);
  } finally {
    resolveInterruptedPost?.();
  }
});

it.each([
  { click: "Cancel" as const, conflictMessage: "This proposed change already completed", hubStatus: "succeeded", delivery: "completed" as const, wantStatus: "Change completed." },
  { click: "Approve" as const, conflictMessage: "This proposed change was cancelled", hubStatus: "rejected", delivery: "rejected" as const, wantStatus: "Cancelled." },
])("reconciles a 409 conflict on $click to the Hub's durable state without a second POST", async ({ click, conflictMessage, hubStatus, delivery, wantStatus }) => {
  let postCount = 0;
  const fetchMock = vi.fn().mockImplementation((url: string, init?: RequestInit) => {
    if (init?.method === "POST") {
      postCount++;
      return Promise.resolve({ ok: false, status: 409, json: async () => ({ message: conflictMessage }) });
    }
    if (init?.method === "GET" && url === "/api/v2/projects/prj_test/conversations/conv_test") {
      return Promise.resolve({
        ok: true,
        status: 200,
        json: async () => ({
          messages: [
            assistantMessage({
              id: "msg_conflict",
              seq: 2,
              kind: "text",
              delivery,
              text: `Edit issue: ${hubStatus}.`,
              data: { operator_action_result: "req_conflict", operator_action_status: hubStatus },
            }),
          ],
        }),
      });
    }
    throw new Error(`unexpected fetch ${init?.method ?? "GET"} ${url}`);
  });
  vi.stubGlobal("fetch", fetchMock);

  render(<InlineActionCard proposal={{ action: { kind: "edit_item", request_id: "req_conflict", project_id: "prj_test" }, conversation_id: "conv_test" }} text="Edit issue" />);
  fireEvent.click(screen.getByRole("button", { name: click }));
  await screen.findByText(wantStatus);
  expect(screen.getByRole("alert").textContent).toBe(`${conflictMessage} (409).`);
  expect(screen.queryByRole("button", { name: "Approve" })).toBeNull();
  expect(screen.queryByRole("button", { name: "Cancel" })).toBeNull();
  expect(postCount).toBe(1);
});

it("keeps a stale card non-actionable after 409 when its terminal decision is on an older page", async () => {
  const proposal = { id: "req_older", request_id: "req_older", kind: "edit_item", project_id: "prj_test", title: "Older edit" };
  const proposalMessage = assistantMessage({
    id: "msg_prop_older",
    seq: 1,
    turn_id: "turn_1",
    kind: "status",
    text: "Older edit proposal",
    data: { operator_action: { action: proposal, conversation_id: "conv_test" } },
  });
  const olderDecisionMessage = assistantMessage({
    id: "msg_dec_older",
    seq: 2,
    kind: "text",
    delivery: "rejected",
    text: "Older edit: rejected.",
    data: { operator_action_result: "req_older", operator_action_status: "rejected" },
  });
  const newerPageMessages = Array.from({ length: 50 }, (_, index) =>
    assistantMessage({
      id: `msg_newer_${index + 3}`,
      seq: index + 3,
      kind: "text",
      text: `Later message ${index + 3}`,
    }),
  );

  let postCount = 0;
  let getCount = 0;
  const conflictMessage = "This proposed change was cancelled; request a fresh proposal";
  const fetchMock = vi.fn().mockImplementation((url: string, init?: RequestInit) => {
    if (init?.method === "POST" && url === "/api/v2/projects/prj_test/conversations/conv_test/actions") {
      postCount++;
      return Promise.resolve({ ok: false, status: 409, json: async () => ({ message: conflictMessage }) });
    }
    if (init?.method === "GET" && url === "/api/v2/projects/prj_test/conversations/conv_test") {
      getCount++;
      return Promise.resolve({
        ok: true,
        status: 200,
        json: async () => ({ messages: newerPageMessages, has_more: true }),
      });
    }
    throw new Error(`unexpected fetch ${init?.method ?? "GET"} ${url}`);
  });
  vi.stubGlobal("fetch", fetchMock);

  const client1 = render(
    <div data-testid="client-1">
      <Timeline detail={detail({ messages: [proposalMessage] })} onLoadOlder={vi.fn()} onRetry={vi.fn()} onDismiss={vi.fn()} />
    </div>,
  );
  const card1 = within(screen.getByTestId("client-1")).getByTestId("operator-action-card");
  fireEvent.click(within(card1).getByRole("button", { name: "Approve" }));

  expect((await within(card1).findByRole("alert")).textContent).toBe(`${conflictMessage} (409).`);
  expect(within(card1).getByRole("status").textContent).toBe("Status could not be confirmed.");
  expect(within(card1).queryByRole("button", { name: "Approve" })).toBeNull();
  expect(within(card1).queryByRole("button", { name: "Cancel" })).toBeNull();
  expect(postCount).toBe(1);
  expect(getCount).toBe(1);

  // Re-checking while the decision remains on an older page keeps the card non-actionable.
  fireEvent.click(within(card1).getByRole("button", { name: "Check status" }));
  await within(card1).findByRole("button", { name: "Check status" });
  expect(within(card1).getByRole("status").textContent).toBe("Status could not be confirmed.");
  expect(within(card1).queryByRole("button", { name: "Approve" })).toBeNull();
  expect(within(card1).queryByRole("button", { name: "Cancel" })).toBeNull();
  expect(postCount).toBe(1);
  expect(getCount).toBe(2);

  // Loading the older page resolves the card directly to its durable cancelled state.
  client1.rerender(
    <div data-testid="client-1">
      <Timeline detail={detail({ messages: [proposalMessage, olderDecisionMessage, ...newerPageMessages] })} onLoadOlder={vi.fn()} onRetry={vi.fn()} onDismiss={vi.fn()} />
    </div>,
  );
  expect(within(card1).getByRole("status").textContent).toBe("Cancelled.");
  expect(within(card1).queryByRole("button", { name: "Approve" })).toBeNull();
  expect(within(card1).queryByRole("button", { name: "Cancel" })).toBeNull();
  expect(postCount).toBe(1);
});

it.each([
  { click: "Approve" as const, mode: "server_error" as const, wantAlert: "Temporary outage (503)." },
  { click: "Cancel" as const, mode: "network_error" as const, wantAlert: "connection reset before Hub" },
])("keeps the proposal actionable across both clients when $click POST fails ($mode) before the Hub records a decision", async ({ click, mode, wantAlert }) => {
  const proposal = { id: "req_unrecorded", request_id: "req_unrecorded", kind: "edit_item", project_id: "prj_test", title: "Edit issue" };
  const proposalMessage = assistantMessage({
    id: "msg_prop_unrecorded",
    seq: 1,
    turn_id: "turn_1",
    kind: "status",
    text: "Edit issue proposal",
    data: { operator_action: { action: proposal, conversation_id: "conv_test" } },
  });

  let postCount = 0;
  let getCount = 0;
  const fetchMock = vi.fn().mockImplementation((url: string, init?: RequestInit) => {
    if (init?.method === "POST" && url === "/api/v2/projects/prj_test/conversations/conv_test/actions") {
      postCount++;
      if (postCount === 1) {
        if (mode === "network_error") {
          return Promise.reject(new Error("connection reset before Hub"));
        }
        return Promise.resolve({ ok: false, status: 503, json: async () => ({ message: "Temporary outage" }) });
      }
      return Promise.resolve({ ok: true, status: 200 });
    }
    if (init?.method === "GET" && url === "/api/v2/projects/prj_test/conversations/conv_test") {
      getCount++;
      return Promise.resolve({
        ok: true,
        status: 200,
        json: async () => ({ messages: [proposalMessage] }),
      });
    }
    throw new Error(`unexpected fetch ${init?.method ?? "GET"} ${url}`);
  });
  vi.stubGlobal("fetch", fetchMock);

  render(
    <div data-testid="client-1">
      <Timeline detail={detail({ messages: [proposalMessage] })} onLoadOlder={vi.fn()} onRetry={vi.fn()} onDismiss={vi.fn()} />
    </div>,
  );
  const card1 = within(screen.getByTestId("client-1")).getByTestId("operator-action-card");
  fireEvent.click(within(card1).getByRole("button", { name: click }));

  expect((await within(card1).findByRole("alert")).textContent).toBe(wantAlert);
  expect(within(card1).queryByRole("status")).toBeNull();
  expect(within(card1).getByRole("button", { name: "Approve" })).toBeTruthy();
  expect(within(card1).getByRole("button", { name: "Cancel" })).toBeTruthy();
  expect(getCount).toBe(1);

  // Client 2 reads the same Hub snapshot with empty storage and agrees the proposal is still open.
  localStorage.clear();
  const client2SnapshotResponse = await fetch("/api/v2/projects/prj_test/conversations/conv_test", {
    method: "GET",
    credentials: "same-origin",
  });
  const client2Snapshot = await client2SnapshotResponse.json() as { messages: (typeof proposalMessage)[] };
  render(
    <div data-testid="client-2">
      <Timeline detail={detail({ messages: client2Snapshot.messages })} onLoadOlder={vi.fn()} onRetry={vi.fn()} onDismiss={vi.fn()} />
    </div>,
  );
  const card2 = within(screen.getByTestId("client-2")).getByTestId("operator-action-card");
  expect(within(card2).queryByRole("status")).toBeNull();
  expect(within(card2).getByRole("button", { name: "Approve" })).toBeTruthy();
  expect(within(card2).getByRole("button", { name: "Cancel" })).toBeTruthy();

  // Client 1 can retry after the transient failure and complete the decision.
  fireEvent.click(within(card1).getByRole("button", { name: click }));
  await within(card1).findByText(click === "Cancel" ? "Cancelled." : "Change completed.");
  expect(within(card1).queryByRole("alert")).toBeNull();
  expect(postCount).toBe(2);
});

it.each([
  {
    name: "still open on Hub (manual Check status)",
    click: "Approve" as const,
    hubCommitted: false,
    deliverPendingClaim: false,
    trigger: "button" as const,
  },
  {
    name: "still open on Hub (browser online event)",
    click: "Cancel" as const,
    hubCommitted: false,
    deliverPendingClaim: false,
    trigger: "online" as const,
  },
  {
    name: "committed on Hub before disconnect",
    click: "Approve" as const,
    hubCommitted: true,
    deliverPendingClaim: false,
    trigger: "button" as const,
  },
  {
    name: "committed on Hub after pending claim delivered (manual Check status)",
    click: "Approve" as const,
    hubCommitted: true,
    deliverPendingClaim: true,
    trigger: "button" as const,
  },
  {
    name: "committed on Hub after pending claim delivered (browser online event)",
    click: "Approve" as const,
    hubCommitted: true,
    deliverPendingClaim: true,
    trigger: "online" as const,
  },
])("keeps request error separate from durable decision when both POST and GET fail, then reconciles both clients when connectivity returns ($name)", async ({ click, hubCommitted, deliverPendingClaim, trigger }) => {
  const proposal = { id: "req_double_fail", request_id: "req_double_fail", kind: "edit_item", project_id: "prj_test", title: "Edit issue" };
  const proposalMessage = assistantMessage({
    id: "msg_prop_double_fail",
    seq: 1,
    turn_id: "turn_1",
    kind: "status",
    text: "Edit issue proposal",
    data: { operator_action: { action: proposal, conversation_id: "conv_test" } },
  });
  const pendingMessage = assistantMessage({
    id: "msg_pending_double_fail",
    seq: 2,
    kind: "status",
    delivery: "sending",
    text: "Edit issue: pending.",
    data: { operator_action_result: "req_double_fail", operator_action_status: "pending" },
  });
  const committedMessage = assistantMessage({
    id: "msg_res_double_fail",
    seq: 2,
    kind: "text",
    delivery: "completed",
    text: "Edit issue: succeeded.",
    data: { operator_action_result: "req_double_fail", operator_action_status: "succeeded" },
  });

  let online = false;
  let postCount = 0;
  let getCount = 0;
  let hubMessages = [proposalMessage];
  let deliverPending: (() => void) | undefined;
  const fetchMock = vi.fn().mockImplementation((url: string, init?: RequestInit) => {
    if (init?.method === "POST" && url === "/api/v2/projects/prj_test/conversations/conv_test/actions") {
      postCount++;
      if (hubCommitted) {
        hubMessages = [proposalMessage, committedMessage];
      }
      if (deliverPendingClaim) {
        deliverPending?.();
      }
      return Promise.reject(new Error("network unreachable"));
    }
    if (init?.method === "GET" && url === "/api/v2/projects/prj_test/conversations/conv_test") {
      getCount++;
      expect(init.credentials).toBe("same-origin");
      if (!online) {
        return Promise.reject(new Error("network still unreachable"));
      }
      return Promise.resolve({
        ok: true,
        status: 200,
        json: async () => ({ messages: hubMessages }),
      });
    }
    throw new Error(`unexpected fetch ${init?.method ?? "GET"} ${url}`);
  });
  vi.stubGlobal("fetch", fetchMock);

  const client1 = render(
    <div data-testid="client-1">
      <Timeline detail={detail({ messages: [proposalMessage] })} onLoadOlder={vi.fn()} onRetry={vi.fn()} onDismiss={vi.fn()} />
    </div>,
  );
  deliverPending = () => {
    client1.rerender(
      <div data-testid="client-1">
        <Timeline detail={detail({ messages: [proposalMessage, pendingMessage] })} onLoadOlder={vi.fn()} onRetry={vi.fn()} onDismiss={vi.fn()} />
      </div>,
    );
  };
  const card1 = within(screen.getByTestId("client-1")).getByTestId("operator-action-card");
  fireEvent.click(within(card1).getByRole("button", { name: click }));

  // Both POST and immediate reconciliation GET fail: request error is shown without claiming a durable terminal failure.
  expect((await within(card1).findByRole("alert")).textContent).toBe("network unreachable");
  expect(within(card1).getByRole("status").textContent).toBe("Status could not be confirmed.");
  expect(within(card1).queryByText("Change failed. Request a fresh proposal.")).toBeNull();
  expect(within(card1).queryByRole("button", { name: "Approve" })).toBeNull();
  expect(within(card1).queryByRole("button", { name: "Cancel" })).toBeNull();
  expect(within(card1).getByRole("button", { name: "Check status" })).toBeTruthy();
  expect(postCount).toBe(1);
  expect(getCount).toBe(1);

  // Restore connectivity; Client 2 loads with empty storage and Client 1 recovers through an authenticated GET without another POST.
  online = true;
  localStorage.clear();
  const client2SnapshotResponse = await fetch("/api/v2/projects/prj_test/conversations/conv_test", {
    method: "GET",
    credentials: "same-origin",
  });
  const client2Snapshot = await client2SnapshotResponse.json() as { messages: typeof hubMessages };
  render(
    <div data-testid="client-2">
      <Timeline detail={detail({ messages: client2Snapshot.messages })} onLoadOlder={vi.fn()} onRetry={vi.fn()} onDismiss={vi.fn()} />
    </div>,
  );
  const card2 = within(screen.getByTestId("client-2")).getByTestId("operator-action-card");

  if (trigger === "button") {
    fireEvent.click(within(card1).getByRole("button", { name: "Check status" }));
  } else {
    window.dispatchEvent(new Event("online"));
  }

  if (hubCommitted) {
    await within(card1).findByText("Change completed.");
    expect(within(card1).queryByRole("alert")).toBeNull();
    expect(within(card1).queryByRole("button", { name: "Approve" })).toBeNull();
    expect(within(card1).queryByRole("button", { name: "Cancel" })).toBeNull();
    expect(within(card2).getByRole("status").textContent).toBe("Change completed.");
    expect(within(card2).queryByRole("button", { name: "Approve" })).toBeNull();
    expect(within(card2).queryByRole("button", { name: "Cancel" })).toBeNull();
  } else {
    await within(card1).findByRole("button", { name: "Approve" });
    expect(within(card1).getByRole("button", { name: "Cancel" })).toBeTruthy();
    expect(within(card1).queryByRole("status")).toBeNull();
    expect(within(card2).getByRole("button", { name: "Approve" })).toBeTruthy();
    expect(within(card2).getByRole("button", { name: "Cancel" })).toBeTruthy();
    expect(within(card2).queryByRole("status")).toBeNull();
  }
  expect(postCount).toBe(1);
});
