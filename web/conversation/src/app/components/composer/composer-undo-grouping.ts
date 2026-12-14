import { closeHistory, isHistoryTransaction } from "@tiptap/pm/history";
import type { Transaction } from "@tiptap/pm/state";
import { ReplaceStep } from "@tiptap/pm/transform";

export const COMPOSER_UNDO_GROUP_DELAY = 1000;

export type ComposerChangeKind = "insert" | "delete" | "other";

const CLIPBOARD_EDIT_META = "composerClipboardEdit";
const COMPOSITION_REPLACE_META = "composerCompositionReplace";

export function markAsClipboardEdit(tr: Transaction, event: "paste" | "cut"): Transaction {
  return tr.setMeta(CLIPBOARD_EDIT_META, event);
}

export function isPasteTransaction(tr: Transaction): boolean {
  return tr.getMeta("uiEvent") === "paste" || tr.getMeta(CLIPBOARD_EDIT_META) === "paste";
}

export function markAsCompositionReplace(tr: Transaction): Transaction {
  return closeHistory(tr).setMeta(COMPOSITION_REPLACE_META, true);
}

function changeKindOf(tr: Transaction): ComposerChangeKind | null {
  if (!tr.docChanged) return null;
  const uiEvent = tr.getMeta("uiEvent");
  if (uiEvent === "paste" || uiEvent === "drop" || uiEvent === "cut") return "other";
  if (tr.getMeta(CLIPBOARD_EDIT_META) != null) return "other";
  if (tr.getMeta("composition") != null || tr.getMeta(COMPOSITION_REPLACE_META)) return "insert";
  if (tr.steps.length !== 1) return "other";
  const [step] = tr.steps;
  if (!(step instanceof ReplaceStep)) return "other";
  const inserts = step.slice.size > 0;
  const deletes = step.to > step.from;
  return inserts && !deletes ? "insert" : deletes && !inserts ? "delete" : "other";
}

export function groupUndoByChangeKind(
  tr: Transaction,
  previous: ComposerChangeKind | null,
): ComposerChangeKind | null {
  if (isHistoryTransaction(tr)) return "other";
  const kind = changeKindOf(tr);
  if (kind === null) return previous;
  if (previous !== null && (kind !== previous || kind === "other")) closeHistory(tr);
  return kind;
}
