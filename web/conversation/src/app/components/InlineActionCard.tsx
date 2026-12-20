import React from "react";
import { Button } from "../../components/ui/button.tsx";
import { readActionResults, type DurableActionStatus } from "../adapters/timelineEntries.ts";
import { useClient } from "../client.ts";
import { issueSplitParent, OperatorActionPreview } from "./OperatorActionPreview.tsx";

type ActionCardStatus = "proposed" | "running" | "cancelling" | "completed" | "cancelled" | "failed" | "uncertain" | "checking";

function proposalActionId(action: Record<string, unknown>): string {
  if (typeof action.request_id === "string" && action.request_id !== "") return action.request_id;
  if (typeof action.id === "string" && action.id !== "") return action.id;
  return "";
}

function proposalDurableStatus(
  durableStatus: DurableActionStatus | undefined,
  action: Record<string, unknown>,
): DurableActionStatus | undefined {
  if (durableStatus !== undefined) return durableStatus;
  if (action.status === "succeeded" || action.status === "completed") return "completed";
  if (action.status === "rejected" || action.status === "cancelled") return "cancelled";
  if (action.status === "failed") return "failed";
  return undefined;
}

function isTerminalDurableStatus(
  status: DurableActionStatus | undefined,
): status is "completed" | "cancelled" | "failed" {
  return status === "completed" || status === "cancelled" || status === "failed";
}

function hasProposalMessage(
  messages: readonly unknown[],
  actionId: string,
): boolean {
  for (const item of messages) {
    if (typeof item !== "object" || item === null || !("data" in item)) continue;
    const data = item.data;
    if (typeof data !== "object" || data === null || !("operator_action" in data)) continue;
    const operatorAction = data.operator_action;
    if (typeof operatorAction !== "object" || operatorAction === null || !("action" in operatorAction)) continue;
    const action = operatorAction.action;
    if (typeof action !== "object" || action === null) continue;
    if (proposalActionId(action as Record<string, unknown>) === actionId) return true;
  }
  return false;
}

type ReconciledActionStatus =
  | { readonly ok: false }
  | { readonly ok: true; readonly status: DurableActionStatus | undefined };

async function readDurableActionStatus(
  conversationPath: string,
  actionId: string,
  signal: AbortSignal,
): Promise<ReconciledActionStatus> {
  if (actionId === "") return { ok: false };
  try {
    const response = await fetch(conversationPath, {
      method: "GET",
      credentials: "same-origin",
      headers: { Accept: "application/json" },
      signal,
    });
    if (!response.ok || typeof response.json !== "function") return { ok: false };
    const snapshot: unknown = await response.json().catch(() => null);
    if (
      typeof snapshot !== "object" ||
      snapshot === null ||
      !("messages" in snapshot) ||
      !Array.isArray(snapshot.messages)
    ) {
      return { ok: false };
    }
    const status = readActionResults(snapshot.messages).get(actionId);
    if (status !== undefined) {
      return { ok: true, status };
    }
    const hasMore = "has_more" in snapshot && snapshot.has_more === true;
    if (hasMore && !hasProposalMessage(snapshot.messages, actionId)) {
      return { ok: false };
    }
    return { ok: true, status: undefined };
  } catch {
    return { ok: false };
  }
}

export function InlineActionCard({ proposal, text, durableStatus }: {
  proposal: { readonly action: Record<string, unknown>; readonly conversation_id: string };
  text: string;
  durableStatus?: DurableActionStatus | undefined;
}): React.ReactElement {
  const client = useClient();
  const [localStatus, setLocalStatus] = React.useState<ActionCardStatus>("proposed");
  const [reconciled, setReconciled] = React.useState<{
    readonly key: string;
    readonly status: DurableActionStatus;
  } | null>(null);
  const [error, setError] = React.useState("");
  const submitting = React.useRef(false);
  const lastDecisionRef = React.useRef<"approve" | "cancel" | null>(null);
  const lastFailureStatusRef = React.useRef<number | null>(null);
  const abortRef = React.useRef<AbortController | null>(null);

  React.useEffect(() => () => {
    abortRef.current?.abort();
  }, []);

  const actionId = proposalActionId(proposal.action);
  const reconcileKey = `${proposal.conversation_id}:${actionId}`;
  const conversationPath = `${client.bootstrap.api_base}/projects/${encodeURIComponent(String(proposal.action.project_id))}/conversations/${encodeURIComponent(proposal.conversation_id)}`;
  const resolvedDurable = proposalDurableStatus(durableStatus, proposal.action);
  const reconciledDurable = reconciled !== null && reconciled.key === reconcileKey ? reconciled.status : undefined;
  const status: ActionCardStatus = isTerminalDurableStatus(resolvedDurable)
    ? resolvedDurable
    : isTerminalDurableStatus(reconciledDurable)
      ? reconciledDurable
      : localStatus === "uncertain" || localStatus === "checking" || localStatus === "completed" || localStatus === "cancelled"
        ? localStatus
        : resolvedDurable ?? reconciledDurable ?? localStatus;
  const canCheckStatus = status === "uncertain" || (status === "running" && localStatus !== "running");
  const refreshStatus = React.useCallback(async () => {
    if (submitting.current || !canCheckStatus) return;
    submitting.current = true;
    abortRef.current?.abort();
    const controller = new AbortController();
    abortRef.current = controller;
    setLocalStatus("checking");
    try {
      const reconciledResult = await readDurableActionStatus(conversationPath, actionId, controller.signal);
      if (controller.signal.aborted) return;
      if (reconciledResult.ok) {
        if (reconciledResult.status !== undefined) {
          setReconciled({ key: reconcileKey, status: reconciledResult.status });
          setLocalStatus("proposed");
          const decision = lastDecisionRef.current;
          const matchedDecision = (decision === "approve" && reconciledResult.status === "completed") || (decision === "cancel" && reconciledResult.status === "cancelled");
          if (matchedDecision) setError("");
          return;
        }
        setReconciled(null);
        setLocalStatus(lastFailureStatusRef.current === 409 ? "uncertain" : "proposed");
        return;
      }
      setLocalStatus("uncertain");
    } finally {
      if (abortRef.current === controller) {
        submitting.current = false;
      }
    }
  }, [actionId, canCheckStatus, conversationPath, reconcileKey]);

  React.useLayoutEffect(() => {
    if (!canCheckStatus) return;
    const handleOnline = () => {
      void refreshStatus();
    };
    window.addEventListener("online", handleOnline);
    return () => {
      window.removeEventListener("online", handleOnline);
    };
  }, [canCheckStatus, refreshStatus]);

  const submitDecision = React.useCallback(async (decision: "approve" | "cancel") => {
    if (submitting.current || status !== "proposed") return;
    submitting.current = true;
    lastDecisionRef.current = decision;
    lastFailureStatusRef.current = null;
    abortRef.current?.abort();
    const controller = new AbortController();
    abortRef.current = controller;
    setError("");
    setLocalStatus(decision === "cancel" ? "cancelling" : "running");
    try {
      let failureStatus: number | null = null;
      let failureMessage = "";
      try {
        const payload = {
          ...proposal.action,
          status: decision === "cancel" ? "rejected" : "approved",
        };
        const response = await fetch(`${conversationPath}/actions`, {
          method: "POST", credentials: "same-origin",
          headers: { "Content-Type": "application/json", "X-CSRF-Token": client.bootstrap.csrf_token },
          body: JSON.stringify(payload),
          signal: controller.signal,
        });
        if (!response.ok) {
          failureStatus = response.status;
          lastFailureStatusRef.current = response.status;
          const failure: unknown = typeof response.json === "function" ? await response.json().catch(() => null) : null;
          const message = typeof failure === "object" && failure !== null && "message" in failure && typeof failure.message === "string"
            ? failure.message : decision === "cancel" ? "The proposal could not be cancelled" : "The change could not be applied";
          failureMessage = `${message} (${response.status}).`;
        } else {
          if (!controller.signal.aborted) {
            setLocalStatus(decision === "cancel" ? "cancelled" : "completed");
          }
          return;
        }
      } catch (failure) {
        if (controller.signal.aborted) return;
        failureMessage = failure instanceof Error ? failure.message : decision === "cancel" ? "The proposal could not be cancelled." : "The change could not be applied.";
      }
      if (controller.signal.aborted) return;
      const reconciledResult = await readDurableActionStatus(conversationPath, actionId, controller.signal);
      if (controller.signal.aborted) return;
      if (reconciledResult.ok) {
        if (reconciledResult.status !== undefined) {
          setReconciled({ key: reconcileKey, status: reconciledResult.status });
          setLocalStatus("proposed");
          const matchedDecision = (decision === "approve" && reconciledResult.status === "completed") || (decision === "cancel" && reconciledResult.status === "cancelled");
          setError(matchedDecision ? "" : failureMessage);
          return;
        }
        setError(failureMessage);
        setLocalStatus(failureStatus === 409 ? "uncertain" : "proposed");
        return;
      }
      setError(failureMessage);
      setLocalStatus("uncertain");
      return;
    } finally {
      if (abortRef.current === controller) {
        submitting.current = false;
      }
    }
  }, [actionId, client, conversationPath, proposal, reconcileKey, status]);
  const argumentsValue = proposal.action.arguments;
  const children = typeof argumentsValue === "object" && argumentsValue !== null && "children" in argumentsValue ? argumentsValue.children : undefined;
  const change = typeof argumentsValue === "object" && argumentsValue !== null
    ? Object.fromEntries(Object.entries(argumentsValue)
      .filter(([key]) => !["project_id", "request_id", "identifier", "expected_revision"].includes(key))
      .map(([key, value]) => [key, proposal.action.kind === "propose_issue_split" && key === "parent_work_item_id"
        ? issueSplitParent(proposal.action, Array.isArray(children) ? children.length : 0).label
        : value]))
    : argumentsValue;
  return <section className="rounded-lg border p-3 space-y-3" data-testid="operator-action-card">
    <p className="text-sm whitespace-pre-wrap break-words">{text}</p>
    <OperatorActionPreview action={proposal.action} />
    <details><summary className="text-xs cursor-pointer">Proposed change</summary><pre className="whitespace-pre-wrap break-all text-xs">{JSON.stringify(change, null, 2)}</pre></details>
    {error === "" ? null : <p role="alert" className="text-xs">{error}</p>}
    {status === "proposed" ? <div className="flex justify-end gap-2">
      <Button variant="outline" size="sm" onClick={() => { void submitDecision("cancel"); }}>Cancel</Button>
      <Button size="sm" onClick={() => { void submitDecision("approve"); }}>Approve</Button>
    </div> : canCheckStatus ? <div className="flex items-center justify-between gap-2">
      <p role="status" className="text-xs">{status === "running" ? "Applying change…" : "Status could not be confirmed."}</p>
      <Button variant="outline" size="sm" onClick={() => { void refreshStatus(); }}>Check status</Button>
    </div> : <p role="status" className="text-xs">{status === "running" ? "Applying change…" : status === "cancelling" ? "Cancelling…" : status === "checking" ? "Checking status…" : status === "completed" ? "Change completed." : status === "cancelled" ? "Cancelled." : "Change failed. Request a fresh proposal."}</p>}
  </section>;
}
