import React from "react";
import { Button } from "../../components/ui/button.tsx";
import type { DurableActionStatus } from "../adapters/timelineEntries.ts";
import { useClient } from "../client.ts";
import { issueSplitParent, OperatorActionPreview } from "./OperatorActionPreview.tsx";

type ActionCardStatus = "proposed" | "running" | "cancelling" | "completed" | "cancelled" | "failed";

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

export function InlineActionCard({ proposal, text, durableStatus }: {
  proposal: { readonly action: Record<string, unknown>; readonly conversation_id: string };
  text: string;
  durableStatus?: DurableActionStatus | undefined;
}): React.ReactElement {
  const client = useClient();
  const [localStatus, setLocalStatus] = React.useState<ActionCardStatus>("proposed");
  const [error, setError] = React.useState("");
  const submitting = React.useRef(false);
  const resolvedDurable = proposalDurableStatus(durableStatus, proposal.action);
  const status: ActionCardStatus = resolvedDurable ?? localStatus;
  const submitDecision = React.useCallback(async (decision: "approve" | "cancel") => {
    if (submitting.current || status !== "proposed") return;
    submitting.current = true;
    setError("");
    setLocalStatus(decision === "cancel" ? "cancelling" : "running");
    try {
      const payload = {
        ...proposal.action,
        status: decision === "cancel" ? "rejected" : "approved",
      };
      const response = await fetch(`${client.bootstrap.api_base}/projects/${encodeURIComponent(String(proposal.action.project_id))}/conversations/${encodeURIComponent(proposal.conversation_id)}/actions`, {
        method: "POST", credentials: "same-origin",
        headers: { "Content-Type": "application/json", "X-CSRF-Token": client.bootstrap.csrf_token },
        body: JSON.stringify(payload),
      });
      if (!response.ok) {
        const failure: unknown = await response.json().catch(() => null);
        const message = typeof failure === "object" && failure !== null && "message" in failure && typeof failure.message === "string"
          ? failure.message : decision === "cancel" ? "The proposal could not be cancelled" : "The change could not be applied";
        throw new Error(`${message} (${response.status}).`);
      }
      setLocalStatus(decision === "cancel" ? "cancelled" : "completed");
    } catch (failure) {
      setError(failure instanceof Error ? failure.message : decision === "cancel" ? "The proposal could not be cancelled." : "The change could not be applied.");
      setLocalStatus("failed");
    } finally { submitting.current = false; }
  }, [client, proposal, status]);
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
    </div> : <p role="status" className="text-xs">{status === "running" ? "Applying change…" : status === "cancelling" ? "Cancelling…" : status === "completed" ? "Change completed." : status === "cancelled" ? "Cancelled." : "Change failed. Request a fresh proposal."}</p>}
  </section>;
}
