import {
  type AttentionItem,
  type IssueProposal,
  type IssueResult,
  type Message,
  type MessageAttachment,
  readAttention,
  readIssueProposal,
  readIssueResult,
} from "../../contracts/index.ts";
import type { ChatAttachment, ChatMessage, ProposedPlan } from "../../types.ts";
import type { WorkLogEntry } from "../../session-logic.ts";
import { deltaText, type ConversationDetail } from "../../runtime/state/conversationState.ts";

export type DurableActionStatus = "running" | "completed" | "cancelled" | "failed";

/** The three cards a status or tool message can carry. */
export interface TimelineCards {
  readonly action?: { readonly action: Record<string, unknown>; readonly conversation_id: string };
  readonly proposal?: IssueProposal;
  readonly issue?: IssueResult;
  readonly attention?: readonly AttentionItem[];
  /** The message's own prose, which the card renders as its preamble. */
  readonly text: string;
}

/** Durable action decisions recorded by the Hub across the loaded transcript. */
export function readActionResults(
  messages: readonly { readonly delivery?: unknown; readonly data?: unknown }[],
): ReadonlyMap<string, DurableActionStatus> {
  const results = new Map<string, DurableActionStatus>();
  for (const message of messages) {
    if (typeof message.data !== "object" || message.data === null) continue;
    const data = message.data as Record<string, unknown>;
    const id = data.operator_action_result;
    if (typeof id !== "string" || id === "") continue;
    const rawStatus = data.operator_action_status;
    if (rawStatus === "rejected" || rawStatus === "cancelled" || message.delivery === "rejected") {
      results.set(id, "cancelled");
    } else if (rawStatus === "succeeded" || rawStatus === "completed" || (rawStatus === undefined && message.delivery === "completed")) {
      results.set(id, "completed");
    } else if (rawStatus === "failed" || message.delivery === "failed") {
      results.set(id, "failed");
    } else if (rawStatus === "pending" || message.delivery === "sending") {
      results.set(id, "running");
    }
  }
  return results;
}

/** The cards on one message, or `undefined` when it carries none. */
export function readTimelineCards(message: Message): TimelineCards | undefined {
  if (message.kind !== "status" && message.kind !== "tool") return undefined;
  const candidate = message.data.operator_action;
  const action = typeof candidate === "object" && candidate !== null && "action" in candidate && "conversation_id" in candidate && typeof candidate.conversation_id === "string" && typeof candidate.action === "object" && candidate.action !== null ? candidate as { action: Record<string, unknown>; conversation_id: string } : undefined;
  const proposal = readIssueProposal(message.data);
  const issue = readIssueResult(message.data);
  const attention = readAttention(message.data);
  if (action === undefined && proposal === undefined && issue === undefined && attention.length === 0) return undefined;
  return {
    ...(action === undefined ? {} : { action }),
    ...(proposal === undefined ? {} : { proposal }),
    ...(issue === undefined ? {} : { issue }),
    ...(attention.length === 0 ? {} : { attention }),
    text: message.text,
  };
}

/** True for a status or tool message that folds into the work log. */
export function isWorkMessage(message: Message): boolean {
  return (
    (message.kind === "status" || message.kind === "tool") &&
    readTimelineCards(message) === undefined
  );
}

export function toChatAttachment(attachment: MessageAttachment): ChatAttachment {
  const shared = {
    id: attachment.id,
    name: attachment.name,
    mimeType: attachment.mime,
    sizeBytes: attachment.size,
    previewUrl: attachment.url,
  };
  return attachment.mime.toLowerCase().startsWith("image/")
    ? { ...shared, type: "image" as const }
    : { ...shared, type: "file" as const, downloadable: true };
}

export function toChatMessage(message: Message, streamingText: string): ChatMessage {
  const cards = readTimelineCards(message);
  const attachments = message.attachments ?? [];
  return {
    id: message.id,

    role: message.role === "user" ? "user" : "assistant",
    // A card owns its own prose, so the spoken body is empty and the copied
    // row draws the card alone.
    text: cards === undefined ? `${message.text}${streamingText}` : "",
    ...(attachments.length === 0
      ? {}
      : { attachments: attachments.map(toChatAttachment) }),
    turnId: message.turn_id,
    streaming: streamingText.length > 0 || message.delivery === "responding",
    createdAt: message.created_at,
    updatedAt: message.updated_at,
  };
}

export function toWorkLogEntry(message: Message): WorkLogEntry {
  const failed = message.delivery === "failed";
  return {
    id: message.id,
    createdAt: message.created_at,
    turnId: message.turn_id,
    label: message.text.length > 0 ? message.text : (message.command_key ?? "Working"),
    tone: failed ? "error" : message.kind === "tool" ? "tool" : "info",
    // The copied `workEntrySignalsSevereFailure` reads this to decide whether
    // a row keeps the severe-failure treatment rather than an ordinary
    // nonzero exit, so a failed delivery is reported as a `.failed` kind.
    sourceActivityKind: failed ? "message.failed" : `message.${message.kind}`,
    ...(message.command_key === null ? {} : { toolTitle: message.command_key }),
  };
}

export interface TimelineSources {
  readonly messages: ReadonlyArray<ChatMessage>;
  readonly proposedPlans: ReadonlyArray<ProposedPlan>;
  readonly workEntries: ReadonlyArray<WorkLogEntry>;
}

export function timelineSources(detail: ConversationDetail): TimelineSources {
  const messages: ChatMessage[] = [];
  const workEntries: WorkLogEntry[] = [];
  const hasContent = (message: Message): boolean =>
    message.text.trim().length > 0 ||
    deltaText(detail.deltas[message.id]).trim().length > 0 ||
    readTimelineCards(message) !== undefined ||
    (message.attachments?.length ?? 0) > 0;
  const populatedTurns = new Set(
    detail.messages.filter((message) =>
      message.role === "assistant" && message.turn_id !== null &&
      !isWorkMessage(message) && hasContent(message),
    ).map((message) => message.turn_id),
  );
  for (const message of detail.messages) {
    if (isWorkMessage(message)) {
      workEntries.push(toWorkLogEntry(message));
      continue;
    }
    if (message.role === "assistant" && message.turn_id !== null &&
      populatedTurns.has(message.turn_id) && !hasContent(message)) continue;
    messages.push(toChatMessage(message, deltaText(detail.deltas[message.id])));
  }
  return { messages, proposedPlans: EMPTY_PROPOSED_PLANS, workEntries };
}

const EMPTY_PROPOSED_PLANS: ReadonlyArray<ProposedPlan> = [];
