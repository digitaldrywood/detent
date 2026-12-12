import { act, fireEvent } from "@testing-library/react";
import type { Editor } from "@tiptap/core";
import { Selection } from "@tiptap/pm/state";

const EMPTY_RECT = {
  bottom: 0,
  height: 0,
  left: 0,
  right: 0,
  toJSON: () => ({}),
  top: 0,
  width: 0,
  x: 0,
  y: 0,
} as DOMRect;

if (typeof Range !== "undefined" && typeof Range.prototype.getBoundingClientRect !== "function") {
  Range.prototype.getBoundingClientRect = () => EMPTY_RECT;
  Range.prototype.getClientRects = () => Object.assign([], { item: () => null }) as unknown as DOMRectList;
}

function editorOf(node: HTMLElement): Editor {
  const editor = (node as HTMLElement & { editor?: Editor }).editor;
  if (!editor) throw new Error("The element is not a mounted TipTap editor.");
  return editor;
}

export function composerText(node: HTMLElement): string {
  return Array.from(node.children, (block) => block.textContent).join("\n");
}

export function composerCaret(
  node: HTMLElement,
): { readonly offset: number; readonly collapsed: boolean } | null {
  const selection = node.ownerDocument.getSelection();
  if (!selection?.anchorNode || !node.contains(selection.anchorNode)) return null;
  const before = node.ownerDocument.createRange();
  before.selectNodeContents(node);
  before.setEnd(selection.anchorNode, selection.anchorOffset);
  return { offset: before.toString().length, collapsed: selection.isCollapsed };
}

export async function focusComposer(node: HTMLElement): Promise<void> {
  await act(async () => {
    const editor = editorOf(node);
    editor.view.dispatch(editor.state.tr.setSelection(Selection.atEnd(editor.state.doc)));
    editor.view.focus();
  });
}

export function pasteComposerText(node: HTMLElement, text: string): void {
  fireEvent.paste(node, {
    clipboardData: {
      files: [],
      getData: (format: string) => format === "text/plain" ? text : "",
    },
  });
}

export async function typeInComposer(node: HTMLElement, text: string): Promise<void> {
  await focusComposer(node);
  pasteComposerText(node, text);
}

export async function setComposerText(node: HTMLElement, text: string): Promise<void> {
  await act(async () => {
    node.focus();
    editorOf(node).commands.selectAll();
  });
  pasteComposerText(node, text);
}
