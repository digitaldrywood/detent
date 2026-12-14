import { Extension, InputRule, type Editor, type JSONContent } from "@tiptap/core";
import { Paragraph } from "@tiptap/extension-paragraph";
import { Fragment, Slice, type ResolvedPos } from "@tiptap/pm/model";
import type { Selection } from "@tiptap/pm/state";
import { ReactNodeViewRenderer } from "@tiptap/react";
import StarterKit from "@tiptap/starter-kit";

import { ComposerCodeBlockNodeView } from "./ComposerCodeBlockNodeView.tsx";
import { collapseShownMarkdownSource, ComposerMarkdownSourceExtension } from "./composer-markdown-source.ts";
import {
  buildTiptapContent,
  ComposerBlockExtensions,
  ComposerBoldExtension,
  ComposerCodeBlockExtension,
  ComposerCodeExtension,
  ComposerItalicExtension,
  ComposerListExtensions,
  ComposerStrikeExtension,
} from "./composer-rich-text-doc.ts";
import { MARKDOWN_SOURCE_MARK } from "./composer-rich-text.ts";
import {
  COMPOSER_UNDO_GROUP_DELAY,
  groupUndoByChangeKind,
  markAsClipboardEdit,
  type ComposerChangeKind,
} from "./composer-undo-grouping.ts";

const ComposerUndoGroupingExtension = Extension.create<
  Record<string, never>,
  { previous: ComposerChangeKind | null }
>({
  name: "composer-undo-grouping",
  addStorage() {
    return { previous: null };
  },
  dispatchTransaction({ transaction, next }) {
    this.storage.previous = groupUndoByChangeKind(transaction, this.storage.previous);
    next(transaction);
  },
});

export function hasAncestor($pos: ResolvedPos, name: string): boolean {
  for (let depth = $pos.depth; depth > 0; depth -= 1) {
    if ($pos.node(depth).type.name === name) return true;
  }
  return false;
}

function listMarkerInputRule(find: RegExp, listType: "bulletList" | "orderedList"): InputRule {
  return new InputRule({
    find,
    handler: ({ state, range, match, chain }) => {
      const marker = match.groups?.marker ?? "-";
      const space = match.groups?.space ?? " ";
      const $from = state.doc.resolve(range.from);
      if ($from.parent.type.name !== "paragraph" || $from.depth !== 1) return null;
      chain()
        .deleteRange(range)
        .wrapInList(
          listType,
          listType === "orderedList" ? { start: Number.parseInt(marker, 10) || 1 } : {},
        )
        .updateAttributes("listItem", { marker, space })
        .run();
      return undefined;
    },
  });
}

const blockquoteInputRule = new InputRule({
  find: /^>([ \t])$/,
  handler: ({ state, range, match, chain }) => {
    const $from = state.doc.resolve(range.from);
    if ($from.parent.type.name !== "paragraph" || $from.depth !== 1) return null;
    chain()
      .deleteRange(range)
      .wrapIn("blockquote", { prefix: `>${match[1] ?? " "}` })
      .run();
    return undefined;
  },
});

const headingInputRule = new InputRule({
  find: /^(#{1,6})([ \t])$/,
  handler: ({ state, range, match, chain }) => {
    const $from = state.doc.resolve(range.from);
    if ($from.parent.type.name !== "paragraph" || $from.depth !== 1) return null;
    chain()
      .deleteRange(range)
      .setNode("heading", { level: match[1]?.length ?? 1, space: match[2] ?? " " })
      .run();
    return undefined;
  },
});

export const COMPOSER_EXTENSIONS = [
  StarterKit.configure({
    blockquote: false,
    bulletList: false,
    codeBlock: false,
    heading: false,
    horizontalRule: false,
    listItem: false,
    link: false,
    orderedList: false,
    underline: false,
    dropcursor: false,
    gapcursor: false,
    trailingNode: false,
    code: false,
    listKeymap: false,
    undoRedo: { newGroupDelay: COMPOSER_UNDO_GROUP_DELAY },
    italic: false,
    bold: false,
    strike: false,
    paragraph: false,
  }),
  Paragraph.extend({
    selectable: false,
    addAttributes() {
      return { ...this.parent?.(), preserveAdjacency: { default: false, rendered: false } };
    },
  }),
  ComposerUndoGroupingExtension,
  ComposerMarkdownSourceExtension,
  ComposerItalicExtension,
  ComposerBoldExtension,
  ComposerStrikeExtension,
  ComposerCodeExtension,
  ComposerCodeBlockExtension.extend({
    addNodeView() {
      return ReactNodeViewRenderer(ComposerCodeBlockNodeView, {
        contentDOMElementTag: "span",
        stopEvent: ({ event }) =>
          event.target instanceof Element &&
          event.target.closest(".chat-markdown-codeblock-header") !== null,
      });
    },
    addInputRules() {
      return [];
    },
  }),
  ...ComposerBlockExtensions.map((extension) => extension.extend({
    addInputRules() {
      return [this.name === "blockquote" ? blockquoteInputRule : headingInputRule];
    },
  })),
  ...ComposerListExtensions.map((extension) =>
    extension.name === "listItem"
      ? extension
      : extension.extend({
          addInputRules() {
            return this.name === "bulletList"
              ? [listMarkerInputRule(/^(?<marker>[-*+])(?<space>[ \t])$/, "bulletList")]
              : [listMarkerInputRule(/^(?<marker>\d{1,9}[.)])(?<space>[ \t])$/, "orderedList")];
          },
        }),
  ),
];

export function insertComposerMarkdown(
  editor: Editor,
  text: string,
  clipboard?: "paste",
  selection?: Selection,
): boolean {
  const { state } = editor;
  const { $from, $to } = selection ?? state.selection;
  const marks = $from.marks();
  const inCode = $from.sameParent($to) && ($from.parent.type.spec.code || state.schema.marks.code?.isInSet(marks));
  const inSource = state.schema.marks[MARKDOWN_SOURCE_MARK]?.isInSet(marks);
  if (inCode || (inSource && !text.includes("\n"))) {
    const tr = state.tr.insertText(text, $from.pos, $to.pos);
    if (clipboard) markAsClipboardEdit(tr, clipboard);
    editor.view.dispatch(clipboard ? tr.scrollIntoView() : tr);
    return true;
  }

  const nested = ["listItem", "blockquote"].some((name) => hasAncestor($from, name));
  const content: JSONContent[] = buildTiptapContent(text, !nested);
  return editor.chain()
    .command(({ tr }) => {
      if (selection) tr.setSelection(selection);
      if (clipboard) markAsClipboardEdit(tr, clipboard);
      return true;
    })
    .command(collapseShownMarkdownSource)
    .command(({ tr, commands }) => {
      const nodes = content.map((json) => tr.doc.type.schema.nodeFromJSON(json));
      const first = nodes[0];
      if (nodes.length === 1 && first?.type.name === "paragraph") {
        tr.replaceSelection(new Slice(first.content, 0, 0));
        return true;
      }
      if (nodes.length < 2) return commands.insertContent(content);
      const open = (node: (typeof nodes)[number]) => node.type.name === "paragraph" ? 1 : 0;
      tr.replaceSelection(new Slice(Fragment.from(nodes), open(nodes[0]!), open(nodes.at(-1)!)));
      return true;
    })
    .run();
}
