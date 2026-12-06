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
  expect(submit).toHaveBeenCalledWith("/api/v2/projects/prj_test/conversations/conv_test/actions", expect.objectContaining({ body: JSON.stringify(action) }));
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

it.each([
  { status: 409, message: "Project configuration changed; request a fresh proposal" },
  { status: 403, message: "Project-management access is required" },
])("shows the workflow refusal for HTTP $status", async ({ status, message }) => {
  const submit = vi.fn().mockResolvedValue({ ok: false, status, json: async () => ({ message }) });
  vi.stubGlobal("fetch", submit);
  render(<InlineActionCard proposal={{ action: { kind: "approve_project_policy", request_id: "workflow", project_id: "prj_test" }, conversation_id: "conv_test" }} text="github_pull_request: false → true" />);
  expect(submit).not.toHaveBeenCalled();
  fireEvent.click(screen.getByRole("button", { name: "Approve" }));
  expect((await screen.findByRole("alert")).textContent).toBe(`${message} (${status}).`);
  expect(screen.queryByRole("button", { name: "Approve" })).toBeNull();
});

it("shows an error and does not mark cancelled when Hub cancellation fails", async () => {
  const submit = vi.fn().mockResolvedValue({ ok: false, status: 409, json: async () => ({ message: "This proposed change already completed" }) });
  vi.stubGlobal("fetch", submit);
  render(<InlineActionCard proposal={{ action: { kind: "edit_item", request_id: "race", project_id: "prj_test" }, conversation_id: "conv_test" }} text="Edit issue" />);
  fireEvent.click(screen.getByRole("button", { name: "Cancel" }));
  expect((await screen.findByRole("alert")).textContent).toBe("This proposed change already completed (409).");
  expect(screen.getByRole("status").textContent).toBe("Change failed. Request a fresh proposal.");
});

it.each([
  { decision: "cancel" as const, hubStatus: "rejected", delivery: "rejected" as const, wantStatus: "Cancelled." },
  { decision: "approve" as const, hubStatus: "succeeded", delivery: "completed" as const, wantStatus: "Change completed." },
])("restores Hub $decision state in a second client with empty storage while allowing another proposal to execute", async ({ decision, hubStatus, delivery, wantStatus }) => {
  const submit = vi.fn().mockResolvedValue({ ok: true });
  vi.stubGlobal("fetch", submit);

  const firstProposal = { id: "req_first", request_id: "req_first", kind: "edit_item", project_id: "prj_test", title: "First edit" };
  const secondProposal = { id: "req_second", request_id: "req_second", kind: "edit_item", project_id: "prj_test", title: "Second edit" };
  const initialMessages = [
    assistantMessage({ id: "msg_prop_1", seq: 1, turn_id: "turn_1", kind: "status", text: "First edit proposal", data: { operator_action: { action: firstProposal, conversation_id: "conv_test" } } }),
    assistantMessage({ id: "msg_prop_2", seq: 2, turn_id: "turn_2", kind: "status", text: "Second edit proposal", data: { operator_action: { action: secondProposal, conversation_id: "conv_test" } } }),
  ];

  // Client 1 opens both proposals and cancels or completes the first.
  const firstClient = render(
    <Timeline detail={detail({ messages: initialMessages })} onLoadOlder={vi.fn()} onRetry={vi.fn()} onDismiss={vi.fn()} />,
  );
  const cardsClient1 = screen.getAllByTestId("operator-action-card");
  expect(cardsClient1).toHaveLength(2);
  fireEvent.click(within(cardsClient1[0]!).getByRole("button", { name: decision === "cancel" ? "Cancel" : "Approve" }));
  await within(cardsClient1[0]!).findByText(wantStatus);
  expect(submit).toHaveBeenCalledTimes(1);
  firstClient.unmount();

  // Client 2 reloads with completely empty localStorage and receives the Hub's durable decision message.
  localStorage.clear();
  const afterDecisionMessages = [
    ...initialMessages,
    assistantMessage({
      id: "msg_res_1",
      seq: 3,
      kind: "text",
      delivery,
      text: `First edit: ${hubStatus}.`,
      data: { operator_action_result: "req_first", operator_action_status: hubStatus },
    }),
  ];
  expect(readActionResults(afterDecisionMessages).get("req_first")).toBe(decision === "cancel" ? "cancelled" : "completed");
  expect(readActionResults([
    assistantMessage({ id: "msg_pending", seq: 4, kind: "status", delivery: "sending", text: "Pending", data: { operator_action_result: "req_pending", operator_action_status: "pending" } }),
    assistantMessage({ id: "msg_failed", seq: 5, kind: "status", delivery: "failed", text: "Failed", data: { operator_action_result: "req_failed", operator_action_status: "failed" } }),
  ]).size).toBe(0);

  render(
    <Timeline detail={detail({ messages: afterDecisionMessages })} onLoadOlder={vi.fn()} onRetry={vi.fn()} onDismiss={vi.fn()} />,
  );
  const cardsClient2 = screen.getAllByTestId("operator-action-card");
  expect(cardsClient2).toHaveLength(2);

  // Proposal 1 is already settled from Hub state and cannot be submitted again.
  expect(within(cardsClient2[0]!).getByRole("status").textContent).toBe(wantStatus);
  expect(within(cardsClient2[0]!).queryByRole("button", { name: "Approve" })).toBeNull();
  expect(within(cardsClient2[0]!).queryByRole("button", { name: "Cancel" })).toBeNull();

  // Proposal 2 is separately authorized and can still execute.
  fireEvent.click(within(cardsClient2[1]!).getByRole("button", { name: "Approve" }));
  await within(cardsClient2[1]!).findByText("Change completed.");
  expect(submit).toHaveBeenCalledTimes(2);
  expect(submit).toHaveBeenLastCalledWith(
    "/api/v2/projects/prj_test/conversations/conv_test/actions",
    expect.objectContaining({ body: JSON.stringify(secondProposal) }),
  );
});
