import {
  joinBackward,
  joinForward,
  joinTextblockBackward,
  joinTextblockForward,
} from "@tiptap/pm/commands";
import {
  Fragment,
  Mark,
  type MarkType,
  type Node as ProseMirrorNode,
  type ResolvedPos,
} from "@tiptap/pm/model";
import { Bold, starInputRegex as boldStarInputRegex } from "@tiptap/extension-bold";
import { Code } from "@tiptap/extension-code";
import { Blockquote } from "@tiptap/extension-blockquote";
import { CodeBlock } from "@tiptap/extension-code-block";
import { Heading } from "@tiptap/extension-heading";
import { Italic, starInputRegex } from "@tiptap/extension-italic";
import {
  combineTransactionSteps,
  getChangedRanges,
  type Command,
  type Editor,
  InputRule,
  markInputRule,
  mergeAttributes,
} from "@tiptap/core";
import { isHistoryTransaction } from "@tiptap/pm/history";
import { canJoin, findWrapping } from "@tiptap/pm/transform";
import { BulletList, ListItem, OrderedList } from "@tiptap/extension-list";
import { Strike, inputRegex as strikeInputRegex } from "@tiptap/extension-strike";
import {
  type EditorState,
  Plugin,
  PluginKey,
  Selection,
  TextSelection,
  type Transaction,
} from "@tiptap/pm/state";
import { ReplaceStep } from "@tiptap/pm/transform";

import { contentColumn, indentWidth, nextOrderedMarkerText } from "./composer-list-continuation";
import {
  inlineMarkdownRuns,
  MARKDOWN_SOURCE_MARK,
  parseInlineMarkdown,
  type RichTextMark,
} from "./composer-rich-text";

type CodePair = { from: number; to: number };

const codePairKey = new PluginKey<CodePair[]>("typedBacktickPairs");

function codePairCaretPlugin(type: MarkType) {
  return new Plugin<CodePair[]>({
    key: codePairKey,
    state: {
      init: () => [],
      apply(tr, pairs) {
        const mapped = pairs.flatMap((pair) => {
          const from = tr.mapping.mapResult(pair.from, 1);
          const to = tr.mapping.mapResult(pair.to, -1);
          return from.deleted || to.deleted ? [] : [{ from: from.pos, to: to.pos }];
        });
        const typed = (tr.getMeta(codePairKey) as CodePair | undefined) ?? composedCodePair(tr);
        return typed ? [...mapped, typed] : mapped;
      },
    },
    props: {
      handleTextInput(view, from, to, text, insert) {
        if (view.composing || from !== to || text !== "`") return false;
        const $from = view.state.doc.resolve(from);
        if (!$from.parent.isTextblock || $from.parent.type.spec.code) return false;
        if (touchesMarkdownSource(view.state, from, to)) return false;
        const before = $from.nodeBefore?.text ?? "";
        if (closesBacktickPair($from)) {
          view.dispatch(insert().setMeta(codePairKey, { from: from - 1, to: from + 1 }));
          return true;
        }
        if (before.endsWith("`")) return false;

        const after = $from.parent.textBetween(
          $from.parentOffset,
          $from.parent.content.size,
          "\n",
          "\n",
        );
        const match = /^([^`\n]+)`(?!`)/.exec(after);
        if (!match) return false;
        const end = from + match[1]!.length;
        let plain = true;
        view.state.doc.nodesBetween(from, end + 1, (node) => {
          if (node.isInline && (!node.isText || node.marks.length > 0)) plain = false;
        });
        if (!plain) return false;
        const tr = insert()
          .delete(end + 1, end + 2)
          .delete(from, from + 1);
        tr.addMark(from, end, type.create());
        tr.setSelection(TextSelection.create(tr.doc, from));
        tr.addStoredMark(type.create());
        view.dispatch(tr);
        return true;
      },
    },
    appendTransaction(transactions, oldState, state) {
      if (!state.selection.empty || oldState.selection.from === state.selection.from) return null;
      if (transactions.some((tr) => tr.docChanged)) return null;
      const pair = codePairKey.getState(state)?.find(({ to }) => to === state.selection.from);
      if (!pair) return null;
      const $start = state.doc.resolve(pair.from);
      const $end = state.selection.$from;
      if (!$start.sameParent($end) || $start.parent.type.spec.code) return null;
      if (
        $start.nodeBefore?.text?.endsWith("`") ||
        $end.nodeAfter?.text?.startsWith("`") ||
        !/^`[^`]+`$/.test(state.doc.textBetween(pair.from, pair.to))
      ) {
        return null;
      }
      let plain = true;
      state.doc.nodesBetween(pair.from, pair.to, (node) => {
        if (node.isInline && (!node.isText || node.marks.length > 0)) plain = false;
      });
      if (!plain) return null;
      const tr = state.tr.delete(pair.to - 1, pair.to).delete(pair.from, pair.from + 1);
      tr.addMark(pair.from, pair.to - 2, type.create());
      tr.setSelection(TextSelection.create(tr.doc, pair.to - 2));
      tr.removeStoredMark(type);
      return tr;
    },
  });
}

function closesBacktickPair($pos: ResolvedPos): boolean {
  return (
    $pos.parent.isTextblock &&
    !$pos.parent.type.spec.code &&
    /(^|[^`])`$/.test($pos.nodeBefore?.text ?? "") &&
    literalBackticksBefore($pos) % 2 === 1
  );
}

function composedCodePair(tr: Transaction): CodePair | undefined {
  if (tr.getMeta("composition") === undefined || tr.steps.length !== 1) {
    return undefined;
  }

  const step = tr.steps[0];
  if (!(step instanceof ReplaceStep) || step.from !== step.to || step.slice.size !== 1) {
    return undefined;
  }

  if (step.slice.content.firstChild?.text !== "`") {
    return undefined;
  }

  if (!closesBacktickPair(tr.before.resolve(step.from))) {
    return undefined;
  }

  return { from: step.from - 1, to: step.from + 1 };
}

export const ComposerCodeExtension = Code.extend({
  excludes: "code",
  exitable: false,
  addProseMirrorPlugins() {
    return [...(this.parent?.() ?? []), codePairCaretPlugin(this.type)];
  },
  addInputRules() {
    return (this.parent?.() ?? []).map(
      (rule) =>
        new InputRule({
          find: rule.find,
          undoable: rule.undoable,
          handler: (props) => {
            if (
              literalBackticksBefore(props.state.doc.resolve(props.range.from)) % 2 === 1 ||
              touchesMarkdownSource(props.state, props.range.from, props.range.to)
            ) {
              return null;
            }

            return rule.handler(props);
          },
        }),
    );
  },
});

function literalBackticksBefore($pos: ResolvedPos): number {
  let count = 0;
  $pos.parent.forEach((node, offset) => {
    if (offset >= $pos.parentOffset) return;
    if (!node.isText) {
      count = 0;
      return;
    }
    if (node.marks.some((mark) => mark.type.spec.code)) return;

    const text = node.text!.slice(0, $pos.parentOffset - offset);
    count += [...text.matchAll(/(?<!`)`(?!`)/g)].length;
  });
  return count;
}

function touchesMarkdownSource(state: EditorState, from: number, to: number): boolean {
  const type = state.schema.marks[MARKDOWN_SOURCE_MARK];
  if (!type) return false;
  if (from < to) return state.doc.rangeHasMark(from, to, type);
  const $pos = state.doc.resolve(from);
  return [$pos.nodeBefore, $pos.nodeAfter].some((node) => node && type.isInSet(node.marks));
}

function markInputRuleOutsideCode(find: RegExp, type: MarkType) {
  const rule = markInputRule({ find, type });
  return new InputRule({
    find,
    handler: (props) => {
      const { state, range, match } = props;
      const code = state.schema.marks.code;
      const content = match[match.length - 1] ?? "";
      const textStart = range.from + match[0].indexOf(content);
      const textEnd = textStart + content.length;
      if (touchesMarkdownSource(state, range.from, range.to)) return null;
      if (
        code &&
        (state.doc.rangeHasMark(range.from + match[0].search(/\S/), textStart, code) ||
          state.doc.rangeHasMark(textEnd, state.selection.from, code))
      ) {
        return null;
      }
      return rule.handler(props);
    },
  });
}

const SURROUND_MARKS: Record<string, string> = { "`": "code", "*": "italic", _: "italic" };

export function surroundSelectionWithMark(
  state: EditorState,
  from: number,
  to: number,
  marker: string,
) {
  const markType = state.schema.marks[SURROUND_MARKS[marker] ?? ""];
  if (!markType || touchesMarkdownSource(state, from, to)) return null;
  const $from = state.doc.resolve(from);
  if (!$from.sameParent(state.doc.resolve(to)) || !$from.parent.type.allowsMarkType(markType)) {
    return null;
  }
  let crossesLine = false;
  state.doc.nodesBetween(from, to, (node) => {
    if (node.type.name === "hardBreak") crossesLine = true;
    return !crossesLine;
  });
  if (crossesLine) return null;
  const tr = state.tr.addMark(from, to, markType.create());
  const paragraph = state.schema.nodes.paragraph!.create(null, tr.doc.resolve(from).parent.content);
  const markdown = serializeEditorDoc(state.doc.type.create(null, paragraph)).value;
  const rebuilt = buildTiptapContent(markdown, false);
  const restored = state.schema.nodeFromJSON({ type: "doc", content: rebuilt });
  return paragraph.content.eq(restored.firstChild!.content) ? tr : null;
}

export const ComposerItalicExtension = Italic.extend({
  addInputRules() {
    return [markInputRuleOutsideCode(starInputRegex, this.type)];
  },
});

export const ComposerBoldExtension = Bold.extend({
  addInputRules() {
    return [markInputRuleOutsideCode(boldStarInputRegex, this.type)];
  },
});

export const ComposerStrikeExtension = Strike.extend({
  addInputRules() {
    return [markInputRuleOutsideCode(strikeInputRegex, this.type)];
  },
});

function withoutBlockChords<Shortcuts extends Record<string, unknown>>(
  shortcuts: Shortcuts | undefined,
  drop: readonly string[],
): Shortcuts {
  return Object.fromEntries(
    Object.entries(shortcuts ?? {}).filter(([key]) => !drop.includes(key)),
  ) as Shortcuts;
}

const LIST_ITEM_CONTENT = "paragraph (paragraph | list | codeBlock)*";

const LIST_NESTING_KEYS = ["Tab", "Shift-Tab"];

export const ComposerCodeBlockExtension = CodeBlock.extend({
  addAttributes() {
    return {
      ...this.parent?.(),
      language: { default: "" },
      fence: { default: "```" },
      indent: { default: "" },
      bodyIndent: { default: "" },
      hasBody: { default: false },
      blankBefore: { default: 0 },
      close: { default: "\n```" },
    };
  },
  addKeyboardShortcuts() {
    return {
      ...withoutBlockChords(this.parent?.(), ["Mod-Alt-c"]),
      Backspace: () => unwrapCodeBlockAtStart(this.editor),
    };
  },
});

function unwrapCodeBlockAtStart(editor: Editor): boolean {
  const { $from, empty } = editor.state.selection;
  if (!empty || $from.depth !== 1 || $from.parent.type.name !== "codeBlock" || $from.parentOffset !== 0) return false;
  const { schema } = editor.state;
  const paragraphs = $from.parent.textContent
    .split("\n")
    .map((line) => schema.nodes.paragraph!.create(null, line ? schema.text(line) : null));
  const start = $from.before();
  const tr = editor.state.tr.replaceWith(start, $from.after(), paragraphs);
  editor.view.dispatch(tr.setSelection(TextSelection.create(tr.doc, start + 1)));
  return true;
}

function codeBlockSource(
  node: ProseMirrorNode,
  followed: boolean,
  containerColumn: number,
): {
  open: string;
  content: string;
  close: string;
} {
  const attrs = node.attrs as Record<string, unknown>;
  let fence = typeof attrs.fence === "string" && attrs.fence ? attrs.fence : "```";
  const language = typeof attrs.language === "string" ? attrs.language : "";
  let close = typeof attrs.close === "string" ? attrs.close : "";
  const indent = String(attrs.indent ?? "");
  const bodyIndent = String(attrs.bodyIndent ?? "");
  const text = node.textContent;
  const hasBody = Boolean(text || attrs.hasBody);
  const lines = hasBody ? text.split("\n").map((line) => bodyIndent + line) : [];
  const content = lines.join("\n");
  const longest = lines.reduce((length, line) =>
    Math.max(length, closingFenceLength(line, fence, containerColumn)), 0);
  if (longest > 0) {
    fence = fence[0]!.repeat(longest + 1);
    if (close) close = `\n${indent}${fence}`;
  }
  if (!close && followed) close = `\n${indent}${fence}`;
  return { open: `${indent}${fence}${language}${hasBody ? "\n" : ""}`, content, close };
}

const ComposerListItemExtension = ListItem.extend({
  content: LIST_ITEM_CONTENT,
  addAttributes() {
    return {
      ...this.parent?.(),
      indent: { default: "" },
      marker: { default: "-" },
      blankBefore: { default: 0 },
      space: { default: " " },
    };
  },
  addCommands() {
    return {
      ...this.parent?.(),
      joinBackward:
        () =>
        ({ state, dispatch }) =>
          ((listItemTypeAt(state.selection.$from) !== null ||
            startsBelowList(state.selection.$from)) &&
            joinTextblockBackward(state, dispatch)) ||
          joinBackward(state, dispatch),
      joinForward:
        () =>
        ({ state, dispatch }) =>
          (listItemTypeAt(state.selection.$from) !== null && deleteAcrossList(state, dispatch)) ||
          joinForward(state, dispatch),
    };
  },
  addKeyboardShortcuts() {
    return {
      ...withoutBlockChords(this.parent?.(), LIST_NESTING_KEYS),
      Backspace: () => this.editor.commands.undoInputRule() || backspaceAcrossList(this.editor),
      Delete: () => deleteAcrossList(this.editor.state, this.editor.view.dispatch),
    };
  },
  renderHTML({ node, HTMLAttributes }) {
    const marker = String(node.attrs.marker);
    return [
      "li",
      mergeAttributes(HTMLAttributes, {
        "data-marker": marker,
        "data-marker-width": Math.min(marker.length, 10),
      }),
      0,
    ];
  },
});

export const ComposerListExtensions = [
  BulletList.extend({
    addProseMirrorPlugins() {
      return [
        ...(this.parent?.() ?? []),
        listNormalizationPlugin(() => this.editor.view.composing),
      ];
    },
    addKeyboardShortcuts() {
      return withoutBlockChords(this.parent?.(), ["Mod-Shift-8"]);
    },
  }),
  OrderedList.extend({
    addKeyboardShortcuts() {
      return withoutBlockChords(this.parent?.(), ["Mod-Shift-7"]);
    },
  }),
  ComposerListItemExtension,
];

const ComposerBlockquoteExtension = Blockquote.extend({
  content: "paragraph+",
  addAttributes() {
    return { ...this.parent?.(), prefix: { default: "> " } };
  },
  addKeyboardShortcuts() {
    return withoutBlockChords(this.parent?.(), ["Mod-Shift-b"]);
  },
});

const ComposerHeadingExtension = Heading.extend({
  addAttributes() {
    return { ...this.parent?.(), space: { default: " " } };
  },
  addKeyboardShortcuts() {
    return {};
  },
});

export const ComposerBlockExtensions = [
  ComposerBlockquoteExtension,
  ComposerHeadingExtension,
];

export function parseOpeningFence(line: string): { fence: string; language: string } | null {
  const match = /^(`{3,}|~{3,})([^\n]*)$/.exec(line);
  if (!match) return null;
  const fence = match[1]!;
  const language = match[2]!;
  if (fence.startsWith("`") && language.includes("`")) return null;
  return { fence, language };
}

export function isClosingFence(line: string, fence: string): boolean {
  return closingFenceLength(line, fence, 0, 0) > 0;
}

function closingFenceLength(line: string, fence: string, containerColumn: number, maxIndent = 3): number {
  const indent = /^[ \t]*/.exec(line)![0];
  const relativeIndent = indentWidth(indent) - containerColumn;
  if (relativeIndent < 0 || relativeIndent > maxIndent) return 0;
  const match = /^(`{3,}|~{3,})[ \t]*\r?$/.exec(line.slice(indent.length));
  if (!match) return 0;
  const run = match[1]!;
  return run[0] === fence[0] && run.length >= fence.length ? run.length : 0;
}

type ListLinePrefix = { kind: "bullet" | "ordered"; indent: string; marker: string; space: string };

function parseListPrefix(line: string): { prefix: ListLinePrefix; markerLength: number } | null {
  const ordered = /^([ \t]*)(\d{1,9}[.)])((?:[ \t]+)|$)/.exec(line);
  if (ordered) {
    return {
      prefix: { kind: "ordered", indent: ordered[1]!, marker: ordered[2]!, space: ordered[3]! },
      markerLength: ordered[0].length,
    };
  }
  const bullet = /^([ \t]*)([-*+])((?:[ \t]+)|$)/.exec(line);
  if (bullet) {
    return {
      prefix: { kind: "bullet", indent: bullet[1]!, marker: bullet[2]!, space: bullet[3]! },
      markerLength: bullet[0].length,
    };
  }
  return null;
}

function listNormalizationPlugin(isComposing: () => boolean) {
  let pending = new Set<number>();
  const key = new PluginKey("composerListNormalization");
  return new Plugin({
    key,
    props: {
      handleDOMEvents: {
        compositionend(view) {
          setTimeout(() => {
            if (!view.isDestroyed && !view.composing && pending.size > 0) {
              view.dispatch(view.state.tr);
            }
          });
          return false;
        },
      },
    },
    appendTransaction(transactions, oldState, state) {
      const undoesInputRule = oldState.plugins.some(
        (plugin) => plugin.spec.isInputRules && plugin.getState(oldState),
      );
      if (undoesInputRule || transactions.some(isHistoryTransaction)) {
        pending.clear();
        return null;
      }
      if (pending.size === 0 && !transactions.some((tr) => tr.docChanged)) return null;
      const changes = combineTransactionSteps(oldState.doc, [...transactions]);
      pending = new Set(
        [...pending].flatMap((pos) => {
          const mapped = changes.mapping.mapResult(pos, 1);
          return mapped.deleted ? [] : [mapped.pos];
        }),
      );
      for (const { newRange } of getChangedRanges(changes)) {
        state.doc.nodesBetween(newRange.from, newRange.to, (node, pos) => {
          if (node.type.name !== "paragraph") return false;
          const parsed = parseListPrefix(paragraphText(node));
          if (parsed && newRange.from <= pos + 1 + parsed.markerLength) pending.add(pos);
          return false;
        });
      }
      if (isComposing() || transactions.some((tr) => tr.getMeta("composition") != null))
        return null;

      const tr = state.tr;
      for (const pos of [...pending].sort((a, b) => b - a)) {
        pending.delete(pos);
        if (state.doc.resolve(pos).depth !== 0) continue;
        const node = state.doc.nodeAt(pos);
        if (node?.type.name !== "paragraph") continue;
        const text = paragraphText(node);
        const parsed = parseListPrefix(text);
        if (!parsed || parsed.prefix.indent) continue;
        const { prefix, markerLength } = parsed;
        if (
          Object.values(state.schema.marks).some((mark) => node.rangeHasMark(0, markerLength, mark))
        )
          continue;
        const active = state.selection.$from.depth === 1 && state.selection.$from.before(1) === pos;
        const content = text.slice(markerLength);
        if (active && prefix.kind === "bullet" && prefix.marker === "-" && !content) {
          pending.add(pos);
          continue;
        }
        if (!prefix.space) continue;
        const listType = state.schema.nodes[prefix.kind === "ordered" ? "orderedList" : "bulletList"];
        if (!listType) continue;
        const attrs =
          prefix.kind === "ordered" ? { start: Number.parseInt(prefix.marker, 10) || 1 } : {};
        const $from = tr.doc.resolve(pos + 1);
        const range = $from.blockRange();
        const wrapping = range && findWrapping(range, listType, attrs);
        if (!range || !wrapping) continue;
        tr.wrap(range, wrapping);
        tr.setNodeMarkup(
          pos + 1,
          undefined,
          { indent: prefix.indent, marker: prefix.marker, space: prefix.space },
        );
        tr.delete(pos + 3, pos + 3 + markerLength);
        joinCompatibleLists(tr, pos + tr.doc.nodeAt(pos)!.nodeSize);
        joinCompatibleLists(tr, pos);
      }
      pending = new Set([...pending].map((pos) => tr.mapping.map(pos, 1)));
      return tr.docChanged ? tr : null;
    },
  });
}

function paragraphText(node: ProseMirrorNode): string {
  return node.textBetween(0, node.content.size, undefined, "\ufffc");
}

function joinCompatibleLists(tr: Transaction, pos: number): void {
  const $pos = tr.doc.resolve(pos);
  const before = $pos.nodeBefore;
  const after = $pos.nodeAfter;
  const delimiter = (list: ProseMirrorNode) =>
    String(list.firstChild?.attrs.marker ?? "").slice(-1);
  if (
    before &&
    after &&
    before.type === after.type &&
    delimiter(before) === delimiter(after) &&
    canJoin(tr.doc, pos)
  ) {
    tr.join(pos);
  }
}

function listKey(prefix: ListLinePrefix): string {
  if (prefix.kind === "ordered") return `ordered:${prefix.marker.slice(-1)}`;
  return `bullet:${prefix.marker}`;
}

type InlineJson = Record<string, unknown>;

interface DocLine {
  list: ListLinePrefix | null;
  inline: InlineJson[];
}

interface PendingItem {
  prefix: ListLinePrefix;
  blankBefore: number;
  content: InlineJson[];
  children: Array<PendingList | { block: InlineJson }>;
}

interface PendingList {
  key: string;
  items: PendingItem[];
}

function listJson(list: PendingList): InlineJson {
  const first = list.items[0]!.prefix;
  const items = list.items.map((item) => {
    const content = [
      { type: "paragraph", content: item.content },
      ...item.children.map((child) => "block" in child ? child.block : listJson(child)),
    ];
    return {
      type: "listItem",
      attrs: {
        indent: item.prefix.indent,
        marker: item.prefix.marker,
        space: item.prefix.space,
        blankBefore: item.blankBefore,
      },
      content,
    };
  });
  if (first.kind === "ordered") {
    return {
      type: "orderedList",
      attrs: { start: Number.parseInt(first.marker, 10) || 1 },
      content: items,
    };
  }
  return { type: "bulletList", content: items };
}

function textJsonForSpan(text: string, marks: RichTextMark[]): Record<string, unknown> {
  const json: Record<string, unknown> = { type: "text", text };
  if (marks.length > 0) {
    json.marks = marks.map((type) => ({ type }));
  }
  return json;
}

export function buildTiptapContent(value: string, blocksEnabled = true): InlineJson[] {
  const buildInline = (content: string): InlineJson[] =>
    parseInlineMarkdown(content, false).map(({ text, marks }) => textJsonForSpan(text, marks));
  const buildDocLine = (line: string): DocLine => {
    const parsed = blocksEnabled ? parseListPrefix(line) : null;
    const content = parsed ? line.slice(parsed.markerLength) : line;
    return { list: parsed?.prefix ?? null, inline: buildInline(content) };
  };

  const sourceLines = value.split("\n");
  type Entry =
    | { opening: NonNullable<ReturnType<typeof parseOpeningFence>>; indent: string }
    | { heading: { level: number; space: string; inline: InlineJson[] } }
    | { quote: { prefix: string; inline: InlineJson[] } }
    | { line: DocLine; indent: string };
  const readEntry = (index: number): Entry | undefined => {
    const line = sourceLines[index];
    if (line === undefined) return undefined;
    const indent = /^[ \t]*/.exec(line)![0];
    const opening = blocksEnabled ? parseOpeningFence(line.slice(indent.length)) : null;
    if (opening) return { opening, indent };
    const heading = blocksEnabled ? /^(#{1,6})([ \t]+)([^\n]*)$/.exec(line) : null;
    if (heading) {
      return { heading: { level: heading[1]!.length, space: heading[2]!, inline: buildInline(heading[3]!) } };
    }
    const quote = blocksEnabled ? /^(>[ \t]*)([^\n]*)$/.exec(line) : null;
    if (quote) return { quote: { prefix: quote[1]!, inline: buildInline(quote[2]!) } };
    return { line: buildDocLine(line), indent };
  };

  const blocks: Record<string, unknown>[] = [];
  let rootLists: PendingList[] = [];
  let stack: { indent: string; list: PendingList; container: PendingItem["children"] }[] = [];
  const flushLists = () => {
    for (const list of rootLists) blocks.push(listJson(list));
    rootLists = [];
    stack = [];
  };
  const openList = (container: PendingItem["children"], key: string): PendingList => {
    const list = { key, items: [] };
    container.push(list);
    return list;
  };
  let openQuote: { prefix: string; content: InlineJson[][] } | null = null;
  const flushQuote = () => {
    if (!openQuote) return;
    blocks.push({
      type: "blockquote",
      attrs: { prefix: openQuote.prefix },
      content: openQuote.content.map((inline) => ({ type: "paragraph", content: inline })),
    });
    openQuote = null;
  };
  const isProseLine = (entry: Entry | undefined, empty: boolean) =>
    entry !== undefined &&
    "line" in entry &&
    !entry.line.list &&
    (entry.line.inline.length === 0) === empty;
  const listParentForIndent = (lineIndent: string) => {
    const width = indentWidth(lineIndent);
    return stack.findLast(({ list }) => {
      const item = list.items.at(-1);
      if (!item) return false;
      const { indent, marker, space } = item.prefix;
      return width >= contentColumn(indent, marker.length, space);
    });
  };
  let blankBefore = 0;
  let nextNonblank = -1;
  let nextEntry: Entry | undefined;
  for (let entryIndex = 0; entryIndex < sourceLines.length; entryIndex += 1) {
    const entry = (entryIndex === nextNonblank ? nextEntry : readEntry(entryIndex))!;
    if ("quote" in entry) {
      flushLists();
      if (openQuote && openQuote.prefix !== entry.quote.prefix) flushQuote();
      openQuote ??= { prefix: entry.quote.prefix, content: [] };
      openQuote.content.push(entry.quote.inline);
      continue;
    }
    if (isProseLine(entry, true)) {
      let next: Entry | undefined;
      if (rootLists.length > 0) {
        if (nextNonblank <= entryIndex) {
          nextNonblank = entryIndex + 1;
          while (sourceLines[nextNonblank] === "") nextNonblank += 1;
          nextEntry = readEntry(nextNonblank);
        }
        next = nextEntry;
        if (next && (
          ("opening" in next && listParentForIndent(next.indent)) ||
          ("line" in next && next.line.list)
        )) {
          blankBefore += 1;
          continue;
        }
      } else if (openQuote) {
        next = readEntry(entryIndex + 1);
      }
      if (isProseLine(next, false)) {
        flushQuote();
        flushLists();
        continue;
      }
    }
    const followsListOrQuote = openQuote !== null || rootLists.length > 0;
    flushQuote();
    if ("opening" in entry) {
      const { opening, indent } = entry;
      const parent = listParentForIndent(indent);
      const item = parent?.list.items.at(-1);
      const prefix = item?.prefix;
      const column = prefix ? contentColumn(prefix.indent, prefix.marker.length, prefix.space) : 0;
      const body: string[] = [];
      let cursor = entryIndex + 1;
      let close = "";
      for (; cursor < sourceLines.length; cursor += 1) {
        const candidate = sourceLines[cursor]!;
        if (closingFenceLength(candidate, opening.fence, column)) {
          close = `\n${candidate}`;
          break;
        }
        if (indentWidth(candidate) < column && !/^[ \t]*\r?$/.test(candidate)) break;
        body.push(candidate);
      }
      entryIndex = close ? cursor : cursor - 1;
      const bodyIndent = body.every((line) => line.startsWith(indent)) ? indent : "";
      const content = body.map((line) => line.slice(bodyIndent.length)).join("\n");
      const code = {
        type: "codeBlock",
        attrs: { ...opening, indent, bodyIndent, close, hasBody: body.length > 0, blankBefore },
        ...(content ? { content: [{ type: "text", text: content }] } : {}),
      };
      if (parent && item) {
        item.children.push({ block: code });
        stack = stack.slice(0, stack.indexOf(parent) + 1);
      } else {
        flushLists();
        blocks.push(code);
      }
      blankBefore = 0;
      continue;
    }
    if ("heading" in entry) {
      flushLists();
      blocks.push({
        type: "heading",
        attrs: { level: entry.heading.level, space: entry.heading.space },
        content: entry.heading.inline,
      });
      continue;
    }
    const line = entry.line;
    if (!line.list) {
      const parent = entry.indent && listParentForIndent(entry.indent);
      const item = parent ? parent.list.items.at(-1)! : null;
      if (parent && item) {
        const { indent, marker, space } = item.prefix;
        const column = contentColumn(indent, marker.length, space);
        if (entry.indent.startsWith(" ".repeat(column))) {
          item.children.push({ block: { type: "paragraph", content: buildInline(sourceLines[entryIndex]!.slice(column)) } });
          stack = stack.slice(0, stack.indexOf(parent) + 1);
          continue;
        }
      }
      flushLists();
      blocks.push({
        type: "paragraph",
        attrs: { preserveAdjacency: followsListOrQuote && line.inline.length > 0 },
        content: line.inline,
      });
      continue;
    }
    const item: PendingItem = { prefix: line.list, blankBefore, content: line.inline, children: [] };
    blankBefore = 0;
    const key = listKey(line.list);
    const indent = line.list.indent;
    for (;;) {
      const top = stack[stack.length - 1];
      if (!top) {
        stack.push({ indent, list: openList(rootLists, key), container: rootLists });
        continue;
      }
      if (top.indent === indent) {
        if (top.list.key !== key) top.list = openList(top.container, key);
        top.list.items.push(item);
        break;
      }
      if (top.indent !== "" && !indent.startsWith(top.indent)) {
        if (stack.length > 1) {
          stack.pop();
          continue;
        }
        top.indent = indent;
        if (top.list.key !== key) top.list = openList(top.container, key);
        top.list.items.push(item);
        break;
      }
      const parent = top.list.items[top.list.items.length - 1];
      if (!parent) {
        top.list.items.push(item);
        break;
      }
      const list = openList(parent.children, key);
      stack.push({ indent, list, container: parent.children });
      list.items.push(item);
      break;
    }
  }
  flushQuote();
  flushLists();
  return blocks;
}

export function buildDocJson(value: string) {
  return { type: "doc", content: buildTiptapContent(value) };
}

export interface RichRun {
  docLen: number;
  mdLen: number;
  openLen: number;
  closeLen: number;
  pmPos: number;
  mdStart: number;
  nodeName?: string;
}

export interface RichDocMap {
  readonly value: string;
  readonly runs: ReadonlyArray<Readonly<RichRun>>;
}

interface RichAccumulator {
  runs: RichRun[];
  value: string;
  md: number;
}

function pushBreakRun(acc: RichAccumulator, position?: number): void {
  const previous = acc.runs[acc.runs.length - 1];
  const pmPos = position ?? (previous ? previous.pmPos + previous.docLen : 1);
  acc.runs.push({
    docLen: 1,
    mdLen: 1,
    openLen: 0,
    closeLen: 0,
    pmPos,
    mdStart: acc.md,
  });
  acc.value += "\n";
  acc.md += 1;
}

function needsBlankLineBetween(blocks: readonly ProseMirrorNode[], index: number): boolean {
  const previous = blocks[index - 1]!;
  const block = blocks[index]!;
  if (block.attrs.preserveAdjacency === true) return false;
  const isEmptyParagraph = (node: ProseMirrorNode | undefined) =>
    node?.type.name === "paragraph" && node.content.size === 0;
  if (LIST_NODE_NAMES.has(previous.type.name)) {
    let next = index;
    while (isEmptyParagraph(blocks[next])) next += 1;
    return blocks[next]?.type.name === "paragraph";
  }
  if (previous.type.name === "blockquote") {
    return block.type.name === "paragraph" && block.content.size > 0;
  }
  return false;
}

function pushBlankLineRun(acc: RichAccumulator, pmPos: number): void {
  acc.runs.push({
    docLen: 0,
    mdLen: 1,
    openLen: 0,
    closeLen: 0,
    pmPos,
    mdStart: acc.md,
  });
  acc.value += "\n";
  acc.md += 1;
}

function appendInlineRuns(
  container: ProseMirrorNode,
  contentStart: number,
  acc: RichAccumulator,
): void {
  const spans: { text: string; marks: RichTextMark[] }[] = [];
  container.forEach((child) => {
    if (child.type.name === "hardBreak") {
      spans.push({ text: "\n", marks: [] });
    } else if (child.isText) {
      const marks = child.marks.flatMap(({ type: { name } }) => {
        switch (name) {
          case "bold":
          case "italic":
          case "strike":
          case "code":
            return [name];
          default:
            return [];
        }
      });
      spans.push({ text: child.text!, marks });
    }
  });
  let pmPos = contentStart;
  for (const { open, text: source, close } of inlineMarkdownRuns(spans)) {
    const docLen = source.length;
    const mdText = open + source + close;
    acc.runs.push({

      docLen,
      mdLen: mdText.length,
      openLen: open.length,
      closeLen: close.length,
      pmPos,
      mdStart: acc.md,
    });
    acc.value += mdText;
    acc.md += mdText.length;
    pmPos += docLen;
  }
  if (spans.length === 0) {
    acc.runs.push({
      docLen: 0,
      mdLen: 0,
      openLen: 0,
      closeLen: 0,
      pmPos: contentStart,
      mdStart: acc.md,
    });
  }
}

const LIST_NODE_NAMES = new Set(["bulletList", "orderedList"]);
const LIST_ITEM_NODE_NAMES = new Set(["listItem"]);

function alignListItemWithSiblings(tr: Transaction, itemType: string): void {
  const $pos = tr.selection.$from;
  if ($pos.depth < 3 || $pos.node(-1).type.name !== itemType) return;
  const item = $pos.node(-1);
  const list = $pos.node(-2);
  const index = $pos.index(-2);
  const sibling =
    index > 0 ? list.child(index - 1) : index + 1 < list.childCount ? list.child(index + 1) : null;
  if (!sibling) return;
  const attrs: Record<string, unknown> = { ...item.attrs, indent: sibling.attrs.indent };
  const marker = typeof sibling.attrs.marker === "string" ? sibling.attrs.marker : "-";
  attrs.marker = index > 0 && /^\d+[.)]$/.test(marker) ? nextOrderedMarkerText(marker) : marker;
  tr.setNodeMarkup($pos.before(-1), undefined, attrs);
  if (typeof attrs.marker === "string" && /^\d+[.)]$/.test(attrs.marker)) {
    renumberFollowingItems(tr, $pos.before(-2), index, attrs.marker);
  }
}

function renumberFollowingItems(
  tr: Transaction,
  listPos: number,
  index: number,
  marker: string,
): void {
  const list = tr.doc.nodeAt(listPos);
  if (!list) return;
  let pos = listPos + 1;
  let previous = marker;
  list.forEach((child, _, childIndex) => {
    if (childIndex > index) {
      previous = nextOrderedMarkerText(previous);
      if (child.attrs.marker !== previous) {
        tr.setNodeMarkup(pos, undefined, { ...child.attrs, marker: previous });
      }
    }
    pos += child.nodeSize;
  });
}

export function splitOrLiftListItem(editor: Editor, prepare: Command): boolean {
  const $from = editor.state.selection.$from;
  const itemType = listItemTypeAt($from);
  if (!itemType) return false;
  const empty = $from.parent.content.size === 0;
  const move: Command = ({ commands, tr }) => {
    const moved = commands.splitListItem(itemType, { space: " ", blankBefore: 0 }) ||
      (empty && commands.liftListItem(itemType));
    if (moved) alignListItemWithSiblings(tr, itemType);
    return moved;
  };
  return editor.can().command(move) && editor.chain().command(prepare).command(move).run();
}

function listItemTypeAt($pos: ResolvedPos): "listItem" | null {
  const name = $pos.depth > 1 ? $pos.node(-1).type.name : null;
  return name === "listItem" ? name : null;
}

function backspaceAcrossList(editor: Editor): boolean {
  const { state } = editor;
  const { $from, empty } = state.selection;
  if (!empty || $from.parentOffset !== 0) return false;
  const itemType = listItemTypeAt($from);
  if (itemType && $from.index(-1) === 0) {
    const lift: Command = ({ commands, tr }) => {
      const moved = commands.liftListItem(itemType);
      if (moved) alignListItemWithSiblings(tr, itemType);
      return moved;
    };
    return editor.chain().command(lift).run() || joinTextblockBackward(state, editor.view.dispatch);
  }
  return startsBelowList($from) && joinTextblockBackward(state, editor.view.dispatch);
}

function startsBelowList($from: ResolvedPos): boolean {
  const before = $from.depth === 1 ? $from.node(0).maybeChild($from.index(0) - 1) : null;
  return (
    before !== null &&
    LIST_NODE_NAMES.has(before.type.name) &&
    $from.parent.type.name !== "codeBlock"
  );
}

function deleteAcrossList(state: EditorState, dispatch?: (tr: Transaction) => void): boolean {
  const { $from, empty } = state.selection;
  if (!empty || !$from.parent.isTextblock || $from.depth === 0) return false;
  if ($from.parentOffset !== $from.parent.content.size) return false;
  const next = Selection.findFrom(state.doc.resolve($from.after()), 1, true);
  if (!next) return false;
  if (next.$from.parent.type.name === "codeBlock") return $from.parent.type.name !== "codeBlock";
  if (!listItemTypeAt($from) && !listItemTypeAt(next.$from)) return false;
  return joinTextblockForward(state, dispatch);
}

function listItemPrefix(item: ProseMirrorNode, empty: boolean): string {
  const attrs = item.attrs as Record<string, unknown>;
  const indent = typeof attrs.indent === "string" ? attrs.indent : "";
  const marker = typeof attrs.marker === "string" && attrs.marker ? attrs.marker : "-";
  const space =
    typeof attrs.space === "string" ? attrs.space || (empty ? "" : " ") : empty ? "" : " ";
  return `${indent}${marker}${space}`;
}

function walkList(list: ProseMirrorNode, listStart: number, acc: RichAccumulator): void {
  let itemPos = listStart + 1;
  let firstItem = true;
  list.content.forEach((item) => {
    if (!firstItem) pushBreakRun(acc);
    firstItem = false;
    for (let index = 0; index < Number(item.attrs.blankBefore); index += 1) pushBreakRun(acc);
    const itemContentStart = itemPos + 1;
    const { indent, marker, space } = item.attrs;
    const column = contentColumn(indent, marker.length, space);
    let childPos = itemContentStart;
    item.content.forEach((child, _, index) => {
      if (index > 0) pushBreakRun(acc);
      if (LIST_NODE_NAMES.has(child.type.name)) {
        walkList(child, childPos, acc);
      } else if (child.type.name === "paragraph") {
        const prefix = index === 0 ? listItemPrefix(item, child.content.childCount === 0) : " ".repeat(column);
        acc.runs.push({
          docLen: 0,
          mdLen: prefix.length,
          openLen: 0,
          closeLen: 0,
          pmPos: childPos + 1,
          mdStart: acc.md,
        });
        acc.value += prefix;
        acc.md += prefix.length;
        appendInlineRuns(child, childPos + 1, acc);
      } else if (child.type.name === "codeBlock") {
        appendCodeBlockRun(child, childPos + 1, true, acc, column);
      }
      childPos += child.nodeSize;
    });
    itemPos += item.nodeSize;
  });
}

function appendCodeBlockRun(
  block: ProseMirrorNode,
  pmPos: number,
  followed: boolean,
  acc: RichAccumulator,
  containerColumn = 0,
): void {
  for (let index = 0; index < Number(block.attrs.blankBefore); index += 1) pushBreakRun(acc);
  const { open, content, close } = codeBlockSource(block, followed, containerColumn);
  const mdLen = open.length + content.length + close.length;
  acc.runs.push({
    docLen: block.content.size,
    mdLen,
    openLen: open.length,
    closeLen: close.length,
    pmPos,
    mdStart: acc.md,
    nodeName: "codeBlock",
  });

  acc.md += mdLen;
  acc.value += open + content + close;
}

function walkBlockquote(quote: ProseMirrorNode, quoteStart: number, acc: RichAccumulator): void {
  const attrs = quote.attrs as Record<string, unknown>;
  const prefix = typeof attrs.prefix === "string" ? attrs.prefix : "> ";
  let childPos = quoteStart + 1;
  let firstLine = true;
  quote.content.forEach((child) => {
    if (!firstLine) pushBreakRun(acc);
    firstLine = false;
    acc.runs.push({
      docLen: 0,
      mdLen: prefix.length,
      openLen: 0,
      closeLen: 0,
      pmPos: childPos + 1,
      mdStart: acc.md,
    });
    acc.value += prefix;
    acc.md += prefix.length;
    if (child.type.name === "paragraph") appendInlineRuns(child, childPos + 1, acc);
    childPos += child.nodeSize;
  });
}

export function serializeSelection(doc: ProseMirrorNode, from: number, to: number): string {
  const slice = doc.slice(from, to);
  const $from = doc.resolve(from);
  let depth = $from.sharedDepth(to);
  let content: Fragment | ProseMirrorNode = slice.content;
  if (slice.content.firstChild?.isInline) {
    content = doc.type.schema.nodes.paragraph!.create(null, slice.content);
  } else {
    while (depth > 0) {
      const shared = $from.node(depth);
      content = shared.copy(Fragment.from(content));
      if (!LIST_ITEM_NODE_NAMES.has(shared.type.name)) break;
      depth -= 1;
    }
  }
  return serializeEditorDoc(doc.type.create(null, content)).value;
}

const serializedDocs = new WeakMap<ProseMirrorNode, RichDocMap>();

export function serializeEditorDoc(doc: ProseMirrorNode): RichDocMap {
  let map = serializedDocs.get(doc);
  if (!map) {
    map = serializeDoc(doc);
    serializedDocs.set(doc, map);
  }
  return map;
}

function serializeDoc(doc: ProseMirrorNode): RichDocMap {
  const acc: RichAccumulator = { runs: [], value: "", md: 0 };
  const blocks: ProseMirrorNode[] = [];
  doc.content.forEach((node) => {
    blocks.push(node);
  });

  let pmBlockStart = 0;
  blocks.forEach((block, blockIndex) => {
    if (blockIndex > 0) pushBreakRun(acc);
    if (blockIndex > 0 && needsBlankLineBetween(blocks, blockIndex)) {
      pushBlankLineRun(acc, pmBlockStart + 1);
    }
    if (LIST_NODE_NAMES.has(block.type.name)) {
      walkList(block, pmBlockStart, acc);
    } else if (block.type.name === "codeBlock") {
      appendCodeBlockRun(block, pmBlockStart + 1, blockIndex < blocks.length - 1, acc);
    } else if (block.type.name === "blockquote") {
      walkBlockquote(block, pmBlockStart, acc);
    } else if (block.type.name === "heading") {
      const attrs = block.attrs as Record<string, unknown>;
      const level = typeof attrs.level === "number" ? attrs.level : 1;
      const space = typeof attrs.space === "string" ? attrs.space : " ";
      const prefix = `${"#".repeat(level)}${space}`;
      acc.runs.push({
        docLen: 0,
        mdLen: prefix.length,
        openLen: 0,
        closeLen: 0,
        pmPos: pmBlockStart + 1,
        mdStart: acc.md,
      });
      acc.value += prefix;
      acc.md += prefix.length;
      appendInlineRuns(block, pmBlockStart + 1, acc);
    } else if (block.type.name === "paragraph") {
      appendInlineRuns(block, pmBlockStart + 1, acc);
    }
    pmBlockStart += block.nodeSize;
  });

  return {
    value: acc.value,
    runs: acc.runs,
  };
}

function styleMarks(marks: readonly Mark[]): readonly Mark[] {
  return marks.filter((mark) => mark.type.name !== MARKDOWN_SOURCE_MARK);
}

function styledEdge(state: EditorState) {
  const { selection } = state;
  if (!selection.empty) return null;
  const { $from } = selection;
  if (!$from.parent.inlineContent) return null;
  const before = styleMarks($from.nodeBefore?.marks ?? Mark.none);
  const after = styleMarks($from.nodeAfter?.marks ?? Mark.none);
  if (Mark.sameSet(before, after)) return null;
  return { before, after, current: styleMarks(state.storedMarks ?? $from.marks()) };
}

export function caretTakesMarksBefore(state: EditorState): boolean {
  const edge = styledEdge(state);
  return edge !== null && Mark.sameSet(edge.current, edge.before);
}

export function stepCaretAcrossStyledEdge(
  state: EditorState,
  direction: -1 | 1,
): Transaction | null {
  const edge = styledEdge(state);
  if (!edge) return null;
  if (!Mark.sameSet(edge.current, edge.before) && !Mark.sameSet(edge.current, edge.after)) {
    return null;
  }
  const target = direction === -1 ? edge.before : edge.after;
  if (Mark.sameSet(edge.current, target)) return null;
  return state.tr.setStoredMarks(target);
}
