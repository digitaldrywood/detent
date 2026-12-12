export type RichTextMark = "bold" | "italic" | "strike" | "code";

interface RichTextSpan {
  text: string;
  marks: RichTextMark[];
}

export const RICH_TEXT_DELIMITERS: Record<RichTextMark, string> = {
  bold: "**",
  italic: "*",
  strike: "~~",
  code: "`",
};

const MARK_NESTING_ORDER: RichTextMark[] = ["strike", "bold", "italic", "code"];

interface SourcePiece {
  start: number;
  end: number;
  marks: RichTextMark[];
}

function sameMarks(left: readonly RichTextMark[], right: readonly RichTextMark[]): boolean {
  return left.length === right.length && left.every((mark, index) => mark === right[index]);
}

const PATH_TOKEN = /(?:[\p{L}\p{N}_/.:@%+=&?#-]|(?<!~)~(?!~))+/gu;
const FILE_EXTENSION = /^\.[a-z][a-z0-9]*(?::\d+){0,2}$/i;
const EMPHASIS_ALTERNATIVES = /^_[^/]+_(?:\/_[^/]+_)+$/;
const WORD_CHARACTER_BEFORE = /[\p{L}\p{M}\p{N}_]$/u;
const WORD_CHARACTER_AFTER = /^[\p{L}\p{M}\p{N}_]/u;
const PUNCTUATION = /^(?!\uFFFC)[\p{P}\p{S}]/u;
const CJK =
  /^[\p{sc=Han}\p{sc=Hiragana}\p{sc=Katakana}\p{sc=Hangul}\p{sc=Bopomofo}\u3000-\u303F\uFF00-\uFFEF]/u;

function literalUnderscoreRuns(text: string): Set<number> {
  const literal = new Set<number>();
  if (!text.includes("_")) return literal;
  for (const match of text.matchAll(PATH_TOKEN)) {
    const token = match[0];
    let bodyEnd = token.length;
    while (bodyEnd > 0 && ".:?".includes(token[bodyEnd - 1]!)) bodyEnd -= 1;
    if (EMPHASIS_ALTERNATIVES.test(token.slice(0, bodyEnd))) continue;
    while (bodyEnd > 0 && token[bodyEnd - 1] === "_") bodyEnd -= 1;
    const body = token.slice(0, bodyEnd);
    const isPath = body.includes("/")
      ? /^~?\/|[.:]/.test(body)
      : FILE_EXTENSION.test(body.slice(body.lastIndexOf(".")));
    if (!isPath) continue;
    let closesInside = false;
    let start = body.indexOf("_");
    while (start !== -1) {
      let end = start;
      while (body[end] === "_") end += 1;
      if (start > 0) {
        literal.add(match.index + start);
        closesInside ||= !WORD_CHARACTER_AFTER.test(body.slice(end, end + 2));
      }
      start = body.indexOf("_", end);
    }
    if (closesInside && body[0] === "_") literal.add(match.index);
  }
  return literal;
}

const HTML_TAG =
  /<(?:\/[A-Za-z][A-Za-z0-9-]*\s*|[A-Za-z][A-Za-z0-9-]*(?:\s+[A-Za-z_:][\w.:-]*(?:\s*=\s*(?:[^\s"'=<>`]+|'[^']*'|"[^"]*"))?)*\s*\/?)>/y;

function parseInlineMarkdownPieces(text: string, underscores = true): SourcePiece[] {
  const literalRuns = underscores ? literalUnderscoreRuns(text) : new Set<number>();
  const root: SourcePiece[] = [];
  const stack: { delimiter: string; mark: RichTextMark; start: number; pieces: SourcePiece[] }[] =
    [];
  const push = (start: number, end: number, marks: RichTextMark[] = []) => {
    if (end <= start) return;
    const pieces = stack.at(-1)?.pieces ?? root;
    const last = pieces.at(-1);
    if (last?.end === start && sameMarks(last.marks, marks)) last.end = end;
    else pieces.push({ start, end, marks });
  };
  let index = 0;
  while (index < text.length) {
    const char = text[index]!;
    if (char === "\\") {
      push(index, Math.min(index + 2, text.length));
      index += 2;
      continue;
    }
    if (char === "<") {
      HTML_TAG.lastIndex = index;
      const tag = HTML_TAG.exec(text)?.[0];
      if (tag) {
        push(index, index + tag.length);
        index += tag.length;
        continue;
      }
    }
    if (char === "`") {
      let open = index;
      while (text[open] === "`") open += 1;
      const length = open - index;
      let close = -1;
      for (let at = open; at < text.length && text[at] !== "\n";) {
        let end = at;
        while (text[end] === "`") end += 1;
        if (end - at === length) {
          close = at;
          break;
        }
        at = Math.max(end, at + 1);
      }
      if (close === -1) {
        push(index, open);
        index = open;
      } else if (length === 1) {
        push(open, close, ["code"]);
        index = close + 1;
      } else {
        push(index, close + length);
        index = close + length;
      }
      continue;
    }
    if (char !== "*" && (char !== "_" || !underscores) && char !== "~") {
      push(index, index + 1);
      index += 1;
      continue;
    }
    let end = index;
    while (text[end] === char) end += 1;
    if (literalRuns.has(index) || (char === "~" && end - index !== 2)) {
      push(index, end);
      index = end;
      continue;
    }
    const beforeUnits = text.slice(Math.max(0, index - 2), index);
    const afterUnits = text.slice(end, end + 2);
    const before = Array.from(beforeUnits).at(-1) ?? "";
    const after = Array.from(afterUnits)[0] ?? "";
    const wordAfter = WORD_CHARACTER_AFTER.test(afterUnits);
    const wordBefore = WORD_CHARACTER_BEFORE.test(beforeUnits);
    const punctuation = (c: string) => PUNCTUATION.test(c) && !CJK.test(c);
    const flanksPunctuation = (c: string) =>
      c === "" || /\s/.test(c) || PUNCTUATION.test(c) || CJK.test(c);
    const canClose =
      before !== "" &&
      !/\s/.test(before) &&
      (!punctuation(before) || flanksPunctuation(after)) &&
      (char !== "_" || !wordAfter);
    const canOpen =
      after !== "" &&
      !/\s/.test(after) &&
      (!punctuation(after) || flanksPunctuation(before)) &&
      (char !== "_" || !wordBefore);
    const runStart = index;
    while (index < end) {
      const top = stack.at(-1);
      const below = stack.at(-2);
      if (
        canClose &&
        end - index === 2 &&
        top?.mark === "italic" &&
        top.delimiter === char &&
        below?.mark === "bold" &&
        text.startsWith(below.delimiter, index) &&
        below.start + 2 === top.start
      ) {
        stack.length -= 2;
        stack.push({ delimiter: char, mark: "italic", start: below.start, pieces: [] });
        for (const piece of top.pieces) push(piece.start, piece.end, ["bold", ...piece.marks]);
        index += 2;
        continue;
      }
      const opensNestedBold =
        top?.mark === "italic" &&
        end - index === 2 &&
        canOpen &&
        (char === "*" || char === "_") &&
        !stack.some((frame) => frame.mark === "bold");
      if (
        !opensNestedBold &&
        canClose &&
        top &&
        top.start < runStart &&
        text.startsWith(top.delimiter, index) &&
        index + top.delimiter.length <= end
      ) {
        stack.pop();
        for (const piece of top.pieces) push(piece.start, piece.end, [top.mark, ...piece.marks]);
        index += top.delimiter.length;
      } else if (canOpen) {
        const length = end - index >= 2 ? 2 : 1;
        const mark = char === "~" ? "strike" : length === 2 ? "bold" : "italic";
        if (stack.some((frame) => frame.mark === mark)) {
          push(index, end);
          index = end;
          continue;
        }
        stack.push({ delimiter: char.repeat(length), mark, start: index, pieces: [] });
        index += length;
      } else {
        push(index, end);
        index = end;
      }
    }
  }
  while (stack.length > 0) {
    const frame = stack.pop()!;
    push(frame.start, frame.start + frame.delimiter.length);
    for (const piece of frame.pieces) push(piece.start, piece.end, piece.marks);
  }
  return root;
}

function inlineSpans(text: string, pieces: SourcePiece[]): RichTextSpan[] {
  const spans: RichTextSpan[] = [];
  for (const { start, end, marks } of pieces) {
    const last = spans.at(-1);
    if (last && sameMarks(last.marks, marks)) {
      last.text += text.slice(start, end);
    } else {
      spans.push({ text: text.slice(start, end), marks });
    }
  }
  return spans;
}

function losslessInlinePieces(text: string): SourcePiece[] {
  const pieces = parseInlineMarkdownPieces(text, false);
  if (pieces.length === 1 && pieces[0]!.end - pieces[0]!.start === text.length && !pieces[0]!.marks.length) {
    return pieces;
  }
  const serialized = inlineMarkdownRuns(inlineSpans(text, pieces))
    .map(({ open, text, close }) => open + text + close).join("");
  return serialized === text ? pieces : [{ start: 0, end: text.length, marks: [] }];
}

export function parseInlineMarkdown(text: string, underscores = true): RichTextSpan[] {
  return inlineSpans(text, underscores ? parseInlineMarkdownPieces(text) : losslessInlinePieces(text));
}

export function inlineMarkdownRuns(spans: readonly RichTextSpan[]) {
  const runs = spans.flatMap(({ text, marks }) => {
    if (marks.length === 0 || marks.includes("code")) return [{ text, marks }];
    const start = text.length - text.trimStart().length;
    const end = Math.max(start, text.trimEnd().length);
    return [text.slice(0, start), text.slice(start, end), text.slice(end)]
      .filter(Boolean).map((text) => ({ text, marks }));
  });
  for (const mark of MARK_NESTING_ORDER) {
    if (mark === "code") continue;
    for (const direction of [1, -1]) {
      let hasContent = false;
      for (
        let index = direction === 1 ? 0 : runs.length - 1;
        index >= 0 && index < runs.length;
        index += direction
      ) {
        const run = runs[index]!;
        if (!run.marks.includes(mark)) {
          hasContent = false;
        } else if (!run.marks.includes("code") && /^\s+$/.test(run.text)) {
          if (!hasContent) run.marks = run.marks.filter((item) => item !== mark);
        } else {
          hasContent = true;
        }
      }
    }
  }

  const markEnds = new Map<RichTextMark, number>();
  const orderedMarks: RichTextMark[][] = [];
  for (let index = runs.length - 1; index >= 0; index -= 1) {
    const marks = runs[index]!.marks;
    for (const mark of MARK_NESTING_ORDER) {
      if (!marks.includes(mark)) markEnds.delete(mark);
      else if (!markEnds.has(mark)) markEnds.set(mark, index);
    }
    orderedMarks[index] = marks.toSorted(
      (a, b) => markEnds.get(b)! - markEnds.get(a)! ||
        MARK_NESTING_ORDER.indexOf(a) - MARK_NESTING_ORDER.indexOf(b),
    );
  }
  for (let index = 1; index < orderedMarks.length; index += 1) {
    const marks = orderedMarks[index]!;
    const retained: RichTextMark[] = [];
    for (const mark of orderedMarks[index - 1]!) {
      if (!marks.includes(mark)) break;
      retained.push(mark);
    }
    orderedMarks[index] = [...retained, ...marks.filter((mark) => !retained.includes(mark))];
  }
  const commonLength = (left: RichTextMark[], right: RichTextMark[]) => {
    let index = 0;
    while (index < left.length && left[index] === right[index]) index += 1;
    return index;
  };

  return runs.map(({ text }, index) => {
    const marks = orderedMarks[index]!;
    const open = marks.slice(commonLength(marks, orderedMarks[index - 1] ?? []))
      .map((mark) => RICH_TEXT_DELIMITERS[mark]).join("");
    const close = marks.slice(commonLength(marks, orderedMarks[index + 1] ?? [])).toReversed()
      .map((mark) => RICH_TEXT_DELIMITERS[mark]).join("");
    return { open, text, close };
  });
}

export const MARKDOWN_SOURCE_MARK = "markdownSource";

export function inlineMarkdownUnitMarks(text: string): Array<RichTextMark[] | null> {
  const result: Array<RichTextMark[] | null> = Array.from({ length: text.length }, () => null);
  for (const { start, end, marks } of losslessInlinePieces(text)) {
    result.fill(marks, start, end);
  }
  return result;
}
