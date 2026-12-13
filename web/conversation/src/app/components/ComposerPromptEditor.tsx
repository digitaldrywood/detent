import type { Editor } from "@tiptap/core";
import { newlineInCode, splitBlockKeepMarks } from "@tiptap/pm/commands";
import { Selection, TextSelection, type Transaction } from "@tiptap/pm/state";
import { EditorContent, useEditor } from "@tiptap/react";
import React from "react";

import { cn } from "../../lib/utils.ts";
import { readSlashQuery } from "../adapters/slashCommands.ts";
import { COMPOSER_EXTENSIONS, hasAncestor, insertComposerMarkdown } from "./composer/composer-extensions.ts";
import {
  convertCodeFenceOnEnter,
  exitCodeBlockOnClosingFence,
  exitCodeBlockOnTrailingBlankLines,
  indentCodeBlock,
  indentedNewlineInCodeBlock,
  selectionInOneCodeBlock,
} from "./composer/composer-code-block.ts";
import { collapseShownMarkdownSource } from "./composer/composer-markdown-source.ts";
import {
  buildDocJson,
  serializeSelection,
  serializeEditorDoc,
  splitOrLiftListItem,
  stepCaretAcrossStyledEdge,
  surroundSelectionWithMark,
} from "./composer/composer-rich-text-doc.ts";
import { ComposerCodeBlockDisabled } from "./composer/ComposerCodeBlockNodeView.tsx";
import { MARKDOWN_SOURCE_MARK } from "./composer/composer-rich-text.ts";

export interface ComposerPromptEditorHandle {
  focus: () => void;
  insertText: (text: string) => void;
}

export type SlashMenuKey = "up" | "down" | "enter" | "tab" | "escape";

export interface ComposerSlashBridge {
  readonly onQueryChange: (query: string | null) => void;
  readonly onKey: (key: SlashMenuKey) => boolean;
}

export interface ComposerPromptEditorProps {
  readonly editorRef?: React.Ref<ComposerPromptEditorHandle>;
  readonly value: string;
  readonly onChange: (value: string) => void;
  readonly onSubmit: () => void;

  readonly onHistoryStep?: (direction: "backward" | "forward") => boolean;
  readonly slash?: ComposerSlashBridge;
  readonly slashListId?: string | null;
  readonly slashActiveId?: string | null;
  readonly placeholder: string;
  readonly disabled?: boolean;
  readonly autoFocus?: boolean;
  readonly focusRequest?: number;
  readonly ariaLabel: string;
  readonly ariaDescribedBy?: string;
  readonly id?: string;
  readonly containerClassName?: string;
  readonly className?: string;
}

const slashKeys: Partial<Record<string, SlashMenuKey>> = {
  ArrowUp: "up",
  ArrowDown: "down",
  Enter: "enter",
  Tab: "tab",
  Escape: "escape",
};

function editorAttributes(props: ComposerPromptEditorProps): Record<string, string> {
  return {
    class: cn(
      "composer-rich-text block max-h-50 min-h-17.5 w-full overflow-y-auto whitespace-pre-wrap wrap-break-word bg-transparent leading-relaxed text-foreground focus:outline-none",
      props.className,
    ),
    "data-testid": "composer-editor",
    role: "textbox",
    "aria-multiline": "true",
    "aria-label": props.ariaLabel,
    "aria-placeholder": props.placeholder,
    ...(props.id === undefined ? {} : { id: props.id }),
    ...(props.ariaDescribedBy === undefined ? {} : { "aria-describedby": props.ariaDescribedBy }),
    ...(props.disabled ? { "aria-disabled": "true" } : {}),
    ...(props.slashListId == null ? {} : { "aria-controls": props.slashListId }),
    ...(props.slashActiveId == null ? {} : { "aria-activedescendant": props.slashActiveId }),
  };
}

function focusEditor(editor: Editor): void {
  if (!editor.isEditable) return;
  if (!editor.view.hasFocus()) {
    editor.view.dispatch(editor.state.tr.setSelection(Selection.atEnd(editor.state.doc)));
    editor.view.focus();
  }
}

function focusAfterEditor(editor: HTMLElement): boolean {
  const document = editor.ownerDocument;
  const controls = document.querySelectorAll<HTMLElement>(
    'a[href], button, input, select, textarea, summary, [tabindex]',
  );
  for (const control of controls) {
    if (
      editor.contains(control) ||
      !(editor.compareDocumentPosition(control) & Node.DOCUMENT_POSITION_FOLLOWING) ||
      control.tabIndex < 0 ||
      control.matches(":disabled") ||
      control.closest('[inert], [hidden], [aria-hidden="true"]')
    ) continue;
    control.focus();
    if (document.activeElement === control) return true;
  }
  return false;
}

function insertNewline(editor: Editor): boolean {
  const { state, view } = editor;
  if (selectionInOneCodeBlock(state)) {
    const dispatch = (tr: Transaction) => view.dispatch(tr.scrollIntoView());
    return (
      (state.selection.$from.depth === 1 && exitCodeBlockOnClosingFence(state, dispatch)) ||
      exitCodeBlockOnTrailingBlankLines(view) ||
      indentedNewlineInCodeBlock(state, dispatch) ||
      newlineInCode(state, dispatch)
    );
  }
  if (convertCodeFenceOnEnter(state, (tr) => view.dispatch(tr))) return true;
  if (splitOrLiftListItem(editor, collapseShownMarkdownSource)) return true;
  const { $from } = state.selection;
  if ($from.parent.content.size === 0 && hasAncestor($from, "blockquote")) {
    if (editor.commands.lift("blockquote")) return true;
  }
  return editor.chain()
    .command(collapseShownMarkdownSource)
    .command(({ state, dispatch }) => splitBlockKeepMarks(state, dispatch))
    .scrollIntoView()
    .run();
}

export function ComposerPromptEditor(props: ComposerPromptEditorProps): React.ReactElement {
  const { value, disabled = false, autoFocus = false, focusRequest } = props;
  const current = React.useRef(props);
  current.current = props;
  const editorRef = React.useRef<Editor | null>(null);
  const lastValue = React.useRef(value);
  const [initialContent] = React.useState(() => buildDocJson(value));
  const [empty, setEmpty] = React.useState(value === "");
  const composing = React.useRef(false);

  const editor = useEditor({
    extensions: COMPOSER_EXTENSIONS,
    content: initialContent,
    editable: !disabled,
    enablePasteRules: false,
    immediatelyRender: true,
    shouldRerenderOnTransaction: false,
    editorProps: {
      attributes: editorAttributes(props),
      handleDOMEvents: {
        compositionstart: () => {
          composing.current = true;
          return false;
        },
        compositionend: () => {
          composing.current = false;
          return false;
        },
        keydown: (_view, event) => {
          if (event.key !== "Enter" ||
              !(composing.current || event.isComposing || event.keyCode === 229)) return false;
          event.stopPropagation();
          return true;
        },
      },
      handleKeyDown: (view, event) => {
        const options = current.current;
        const instance = editorRef.current;
        if (options.disabled || !instance || composing.current || event.isComposing) return false;

        const modified = event.shiftKey || event.altKey || event.ctrlKey || event.metaKey;
        const slashKey = slashKeys[event.key];
        if (!modified && slashKey && options.slash?.onKey(slashKey)) {
          event.preventDefault();
          return true;
        }
        if (event.key === "Enter") {
          event.preventDefault();
          event.stopPropagation();
          if (modified) insertNewline(instance);
          else options.onSubmit();
          return true;
        }
        if (event.key === "Escape" && !modified && selectionInOneCodeBlock(view.state) && focusAfterEditor(view.dom)) {
          event.preventDefault();
          event.stopPropagation();
          return true;
        }
        if (event.key === "Tab" && !event.altKey && !event.ctrlKey && !event.metaKey &&
            selectionInOneCodeBlock(view.state)) {
          return indentCodeBlock(view.state, event.shiftKey ? "out" : "in", (tr) => view.dispatch(tr));
        }
        if (!modified && view.state.selection.empty) {
          if (event.key === "ArrowUp" || event.key === "ArrowDown") {
            if (options.onHistoryStep?.(event.key === "ArrowUp" ? "backward" : "forward")) return true;
          }
          if (event.key === "ArrowLeft" || event.key === "ArrowRight") {
            const step = stepCaretAcrossStyledEdge(view.state, event.key === "ArrowLeft" ? -1 : 1);
            if (step) {
              view.dispatch(step);
              return true;
            }
          }
        }
        return false;
      },
      handleTextInput: (view, from, to, text) => {
        const { selection } = view.state;
        if (view.composing || composing.current || !(selection instanceof TextSelection) ||
            selection.empty || selection.from !== from || selection.to !== to) return false;
        const closer = { '"': '"', "'": "'", "`": "`", "*": "*", "~": "~", "(": ")", "[": "]", "{": "}" }[text];
        if (!closer) return false;
        let styled = false;
        view.state.doc.nodesBetween(from, to, (node) => {
          styled ||= node.isText && node.marks.some((mark) => mark.type.name !== MARKDOWN_SOURCE_MARK);
        });
        if (styled) return false;
        const marked = surroundSelectionWithMark(view.state, from, to, text);
        if (marked) {
          view.dispatch(marked);
        } else {
          const tr = view.state.tr.insertText(closer, to).insertText(text, from);
          view.dispatch(tr.setSelection(TextSelection.create(tr.doc, from + 1, to + 1)));
        }
        return true;
      },
      handlePaste: (_view, event) => {
        const clipboard = event.clipboardData;
        const instance = editorRef.current;
        if (!instance || !clipboard || clipboard.files.length > 0) return false;
        const text = clipboard.getData("text/plain");
        if (!text) return false;
        return insertComposerMarkdown(instance, text, "paste");
      },
      clipboardTextSerializer: (_slice, view) =>
        serializeSelection(view.state.doc, view.state.selection.from, view.state.selection.to),
    },
    onUpdate: ({ editor }) => {
      setEmpty(editor.isEmpty);
      const text = serializeEditorDoc(editor.state.doc).value;
      if (text === lastValue.current) return;
      lastValue.current = text;
      current.current.onChange(text);
      current.current.slash?.onQueryChange(readSlashQuery(text));
    },
  });
  editorRef.current = editor;

  React.useLayoutEffect(() => {
    if (!editor) return;
    editor.setOptions({ editable: !disabled, editorProps: { ...editor.options.editorProps, attributes: editorAttributes(props) } });
  }, [editor, disabled, props]);

  React.useLayoutEffect(() => {
    if (!editor) return;
    if (lastValue.current === value) {
      current.current.slash?.onQueryChange(readSlashQuery(value));
      return;
    }
    let cancelled = false;
    queueMicrotask(() => {
      if (cancelled || editor.isDestroyed) return;
      lastValue.current = value;
      editor.chain()
        .setContent(buildDocJson(value), { emitUpdate: false })
        .command(({ tr }) => {
          tr.setSelection(Selection.atEnd(tr.doc));
          tr.setMeta("addToHistory", false);
          return true;
        })
        .run();
      setEmpty(editor.isEmpty);
      current.current.slash?.onQueryChange(readSlashQuery(value));
    });
    return () => {
      cancelled = true;
    };
  }, [editor, value]);

  React.useEffect(() => {
    if (!editor || disabled || !autoFocus) return;
    const active = editor.view.dom.ownerDocument.activeElement;
    if (focusRequest !== undefined || !active?.matches("input, textarea, select, [contenteditable='true']")) {
      focusEditor(editor);
    }
  }, [autoFocus, disabled, editor, focusRequest]);

  React.useImperativeHandle(props.editorRef, () => ({
    focus: () => {
      if (editor) focusEditor(editor);
    },
    insertText: (text) => {
      if (!editor || !text) return;
      const selection = editor.view.hasFocus() ? editor.state.selection : Selection.atEnd(editor.state.doc);
      insertComposerMarkdown(editor, text, undefined, selection);
    },
  }), [editor]);

  return (
    <div className={cn(
      "relative [font-family:var(--font-composer,var(--font-sans))] [font-size:var(--font-size-prompt,0.875rem)] [@media(max-width:39.999rem)_and_(pointer:coarse)]:[font-size:max(var(--font-size-prompt,1rem),16px)]",
      props.containerClassName,
    )}>
      <ComposerCodeBlockDisabled value={disabled}>
        <EditorContent editor={editor} />
      </ComposerCodeBlockDisabled>
      {empty && (
        <div aria-hidden="true" className="pointer-events-none absolute inset-0 leading-relaxed text-placeholder/75">
          {props.placeholder}
        </div>
      )}
    </div>
  );
}
