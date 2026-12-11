import { getSchema } from "@tiptap/core";
import { describe, expect, it } from "vitest";

import { COMPOSER_EXTENSIONS } from "./composer-extensions.ts";
import { buildDocJson, serializeEditorDoc, serializeSelection } from "./composer-rich-text-doc.ts";

const schema = getSchema(COMPOSER_EXTENSIONS);

function parse(markdown: string) {
  const doc = schema.nodeFromJSON(buildDocJson(markdown));
  doc.check();
  return doc;
}

describe("composer Markdown document", () => {
  it.each([
    "first line\nsecond line\n\nlast line\n",
    "**bold** and *italic* and ~~strike~~, then `inline`",
    "# Heading\n\n> quoted\n> another line",
    "- parent\n  - child\n  - sibling\n- uncle",
    "1. ordered\n   - bullet child\n2. next",
    "3) first\n4) next",
    "para\n- item\n\npara",
    "1. list\nplain prose\nsecond line",
    "> quote\nplain prose",
    "```ts\n  indented\n    deeper\n```",
    "~~~py\ncode\n~~~",
    "````\n```\n````",
    "```ts\n",
    "```ts\n\n```",
    "```ts\ncode without a closing fence",
    "```ts\n**plain code** and @README.md\n```",
  ])("round-trips %j", (markdown) => {
    const doc = parse(markdown);
    expect(serializeEditorDoc(doc).value).toBe(markdown);
  });

  it.each([
    "src/__test__.go and __init__.py",
    "src/**/test_*.go",
    "**foo****bar**",
    "**bold**___word___**again**",
    "unmatched * and ** and `",
    String.raw`C:\src\main_test.go and \*literal\*`,
    '<span data-glob="**foo****bar**">example</span>',
    "before <a title='***a***' data-path='src/**/a' data-code='`cmd`'>link</a> after",
    "**a *b*** and *c **d***",
    "**a\u00a0*b*\u00a0c**",
  ])("preserves inline source %j byte-for-byte", (markdown) => {
    expect(serializeEditorDoc(parse(markdown)).value).toBe(markdown);
  });

  it.each([false, true])("round-trips a numbered list with an indented fence (blank separators %s)", (loose) => {
    const markdown = [
      "3. Run `example`",
      ...(loose ? [""] : []),
      "   ```sh",
      "   example --check",
      "   ```",
      ...(loose ? [""] : []),
      "4. Check the **result**",
      "",
      "First line",
      "Second line",
    ].join("\n");
    const doc = parse(markdown);
    expect(doc.firstChild?.type.name).toBe("orderedList");
    expect(doc.firstChild?.firstChild?.lastChild?.type.name).toBe("codeBlock");
    expect(doc.firstChild?.firstChild?.lastChild?.textContent).toBe("example --check");
    expect(serializeEditorDoc(doc).value).toBe(markdown);
  });

  it.each([2, 3, 4, 5])("accepts a list fence closer indented by %i spaces", (indent) => {
    const closer = " ".repeat(indent) + "```";
    const markdown = ["- Run", "   ```sh", "   example --check", closer, "- Next"].join("\n");
    const doc = parse(markdown);
    const list = doc.firstChild;
    expect(list?.firstChild?.lastChild?.textContent).toBe("example --check");
    expect(list?.childCount).toBe(2);
    expect(list?.lastChild?.textContent).toBe("Next");
    expect(serializeEditorDoc(doc).value).toBe(markdown);
  });

  it("keeps a fence four spaces beyond the list content column inside the code", () => {
    const markdown = ["- Run", "   ```sh", "      ```", "  ```", "- Next"].join("\n");
    const doc = parse(markdown);
    const list = doc.firstChild;
    expect(list?.firstChild?.lastChild?.textContent).toBe("   ```");
    expect(list?.lastChild?.textContent).toBe("Next");
    expect(serializeEditorDoc(doc).value).toBe(markdown);
  });

  it("keeps list markers when copying across items", () => {
    const doc = parse("3) one\n4) two");
    expect(serializeSelection(doc, 3, 13)).toBe("3) one\n4) two");
  });

  it("writes code containing a closing fence inside a longer fence", () => {
    const doc = schema.node("doc", null, [
      schema.node("codeBlock", { fence: "```", close: "\n```" }, [schema.text("initial\n```\nfinal")]),
    ]);
    const markdown = serializeEditorDoc(doc).value;
    expect(markdown).toBe("````\ninitial\n```\nfinal\n````");
    expect(parse(markdown).childCount).toBe(1);
  });
});
