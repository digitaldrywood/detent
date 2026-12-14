/* @vitest-environment jsdom */
import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import type { Editor } from "@tiptap/core";
import { useState } from "react";
import { afterEach, describe, expect, it, onTestFinished, vi } from "vitest";

import { ComposerPromptEditor } from "../../src/app/components/ComposerPromptEditor.tsx";
import { buildDocJson, serializeEditorDoc } from "../../src/app/components/composer/composer-rich-text-doc.ts";
import { focusComposer, pasteComposerText } from "./composerInput.ts";

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
});

function typeMarkdown(node: HTMLElement, text: string): void {
  const editor = (node as HTMLElement & { editor: Editor }).editor;
  act(() => {
    for (const char of text) {
      const { view, state } = editor;
      const { from, to } = state.selection;
      const insert = () => state.tr.insertText(char, from, to);
      if (!view.someProp("handleTextInput", (handle) => handle(view, from, to, char, insert))) {
        view.dispatch(insert());
      }
    }
  });
}

function controlled(initialDraft = "") {
  const onSubmit = vi.fn();
  const onChange = vi.fn();
  function Draft() {
    const [draft, setDraft] = useState(initialDraft);
    return (
      <>
        <button type="button">Attach</button>
        <ComposerPromptEditor value={draft} placeholder="Write a message" ariaLabel="Message"
          onChange={(value) => { onChange(value); setDraft(value); }} onSubmit={onSubmit} />
        <button type="button" onClick={onSubmit}>Send</button>
      </>
    );
  }
  render(<Draft />);
  return { node: screen.getByRole("textbox", { name: "Message" }), onChange, onSubmit };
}

describe("rich text composer", () => {
  it.each([
    ["**bold**", "strong", "bold"],
    ["*italic*", "em", "italic"],
    ["~~struck~~", "s", "struck"],
    ["`inline`", "code", "`inline`"],
    ["# Heading", "h1", "Heading"],
    ["> quoted", "blockquote", "quoted"],
    ["- bullet", "ul", "bullet"],
    ["3. numbered", "ol", "numbered"],
  ])("styles %s as it is typed and reports Markdown", async (markdown, element, text) => {
    const { node, onChange } = controlled();
    await focusComposer(node);
    typeMarkdown(node, markdown);
    expect(node.querySelector(element)?.textContent).toBe(text);
    expect(onChange).toHaveBeenLastCalledWith(markdown);
  });

  it("opens a typed fence with Shift+Enter, keeps code literal, and sends with Enter", async () => {
    const { node, onChange, onSubmit } = controlled();
    await focusComposer(node);
    typeMarkdown(node, "```sh");
    fireEvent.keyDown(node, { key: "Enter", shiftKey: true });
    typeMarkdown(node, "  example **literal**");
    fireEvent.keyDown(node, { key: "Enter", shiftKey: true });
    await waitFor(() => expect(node.querySelector("pre code")?.textContent).toBe("  example **literal**\n  "));
    expect(onChange).toHaveBeenLastCalledWith("```sh\n  example **literal**\n  \n```");
    expect(onSubmit).not.toHaveBeenCalled();
    fireEvent.keyDown(node, { key: "Enter" });
    expect(onSubmit).toHaveBeenCalledOnce();
  });

  it.each([
    ["Shift+Enter", { key: "Enter", shiftKey: true }, 3],
    ["ArrowDown", { key: "ArrowDown" }, 1],
  ] as const)("leaves a pasted list item's fence with %s", async (_shortcut, key, presses) => {
    const markdown = "3. Run the check\n   ```sh\n   example --check\n   ```";
    const { node, onChange } = controlled();
    const editor = (node as HTMLElement & { editor: Editor }).editor;
    await focusComposer(node);
    pasteComposerText(node, markdown);
    expect(editor.state.selection.$from.parent.type.name).toBe("codeBlock");

    for (let press = 0; press < presses; press += 1) fireEvent.keyDown(node, key);
    const { $from } = editor.state.selection;
    expect($from.parent.type.name).toBe("paragraph");
    expect($from.node(-1).type.name).toBe("listItem");
    expect($from.node(-1).child($from.index(-1) - 1).textContent).toBe("example --check");

    typeMarkdown(node, "Check the result");
    const expected = `${markdown}\n   Check the result`;
    expect(onChange).toHaveBeenLastCalledWith(expected);
    const reopened = editor.schema.nodeFromJSON(buildDocJson(expected));
    reopened.check();
    expect(reopened.eq(editor.state.doc)).toBe(true);
    expect(serializeEditorDoc(reopened).value).toBe(expected);
  });

  it("pastes and reopens a numbered draft with formatted inline text, code and plain lines", async () => {
    const markdown = [
      "3. Run `example`",
      "   ```sh",
      "   example --check",
      "   ```",
      "4. Check the **result**",
      "",
      "First line",
      "Second line",
    ].join("\n");

    const { node, onChange } = controlled();
    await focusComposer(node);
    pasteComposerText(node, markdown);
    expect(onChange).toHaveBeenLastCalledWith(markdown);
    expect(node.querySelector("ol")?.start).toBe(3);
    await waitFor(() => expect(node.querySelector("ol pre code")?.textContent).toBe("example --check"));
    expect(node.querySelector("strong")?.textContent).toBe("result");
    expect(within(node).getByText("Second line")).toBeTruthy();

    cleanup();
    const onExternalChange = vi.fn();
    const props = {
      id: "draft", ariaLabel: "Message", ariaDescribedBy: "prompt-help",
      placeholder: "Write a message", onChange: onExternalChange, onSubmit: vi.fn(),
    };
    const mounted = render(<ComposerPromptEditor {...props} value="" />);
    mounted.rerender(<ComposerPromptEditor {...props} value={markdown} />);
    const reopened = screen.getByRole("textbox", { name: "Message" });
    await waitFor(() => expect(reopened.querySelector("ol pre code")?.textContent).toBe("example --check"));
    expect(reopened.querySelector("li code")?.textContent).toBe("example");
    expect(within(reopened).getByText("First line")).toBeTruthy();
    expect(onExternalChange).not.toHaveBeenCalled();
  });

  it.each([
    ["_test", "src/main_test.go", ["src/main_test.go"]],
    ["_test\nsrc/other", "src/main_test\nsrc/other.go", ["src/main_test", "src/other.go"]],
  ])("pastes %j at the caret and round-trips the result", async (paste, markdown, lines) => {
    const { node, onChange } = controlled("src/main.go");
    const editor = (node as HTMLElement & { editor: Editor }).editor;
    await focusComposer(node);
    act(() => { editor.commands.setTextSelection(1 + "src/main".length); });
    pasteComposerText(node, paste);
    expect(onChange).toHaveBeenLastCalledWith(markdown);
    expect(Array.from(node.children, (block) => block.textContent)).toEqual(lines);
    const { $from } = editor.state.selection;
    expect($from.parent.textContent.slice($from.parentOffset)).toBe(".go");
    const [draft] = onChange.mock.lastCall!;
    expect(serializeEditorDoc(editor.schema.nodeFromJSON(buildDocJson(draft))).value).toBe(markdown);
  });

  it("indents with Tab and lets Escape reach Send from a code-only draft", async () => {
    const user = userEvent.setup();
    const markdown = "```sh\necho hello\n```";
    const { node, onChange, onSubmit } = controlled(markdown);
    await focusComposer(node);
    const editor = (node as HTMLElement & { editor: Editor }).editor;
    act(() => { editor.commands.setTextSelection(1); });

    await user.tab();
    expect(document.activeElement).toBe(node);
    expect(onChange).toHaveBeenLastCalledWith("```sh\n  echo hello\n```");
    await user.tab({ shift: true });
    expect(document.activeElement).toBe(node);
    expect(onChange).toHaveBeenLastCalledWith(markdown);

    await user.keyboard("{Escape}");
    expect(document.activeElement).toBe(screen.getByRole("button", { name: "Send" }));
    await user.keyboard("{Enter}");
    expect(onSubmit).toHaveBeenCalledOnce();
  });

  it.each(["**foo****bar**", '<span data-glob="**foo****bar**">example</span>'])(
    "keeps %j when typed and when pasted",
    async (markdown) => {
      const typed = controlled();
      await focusComposer(typed.node);
      typeMarkdown(typed.node, markdown);
      expect(typed.onChange).toHaveBeenLastCalledWith(markdown);

      cleanup();
      const pasted = controlled();
      await focusComposer(pasted.node);
      pasteComposerText(pasted.node, markdown);
      expect(pasted.onChange).toHaveBeenLastCalledWith(markdown);
    },
  );

  it("preserves edited Markdown when the caret leaves formatted text", async () => {
    const { node, onChange } = controlled("**foobar** suffix");
    const editor = (node as HTMLElement & { editor: Editor }).editor;
    await focusComposer(node);
    act(() => { editor.commands.setTextSelection(1 + "foo".length); });
    pasteComposerText(node, "****");
    await focusComposer(node);
    expect(onChange).toHaveBeenLastCalledWith("**foo****bar** suffix");
  });

  it.each(["plain text", "- list item"])("lets Tab leave %j in both directions", async (markdown) => {
    const user = userEvent.setup();
    const { node } = controlled(markdown);
    await focusComposer(node);
    await user.tab();
    expect(document.activeElement).toBe(screen.getByRole("button", { name: "Send" }));
    await focusComposer(node);
    await user.tab({ shift: true });
    expect(document.activeElement).toBe(screen.getByRole("button", { name: "Attach" }));
  });

  it("changes the code language and copies the code without its fence", async () => {
    const writeText = vi.fn().mockResolvedValue(undefined);
    const clipboard = { writeText };
    const navigator = window.navigator;
    const original = Object.getOwnPropertyDescriptor(navigator, "clipboard");
    Object.defineProperty(navigator, "clipboard", { configurable: true, value: clipboard });
    onTestFinished(() => {
      if (original) Object.defineProperty(navigator, "clipboard", original);
      else Reflect.deleteProperty(navigator, "clipboard");
    });
    const onChange = vi.fn();
    render(
      <ComposerPromptEditor value={"```sh title=Example\necho hello\n```"} onChange={onChange}
        onSubmit={vi.fn()} ariaLabel="Message" placeholder="Write a message" />,
    );
    const copy = await screen.findByRole("button", { name: "Copy code" });
    fireEvent.click(copy);
    await waitFor(() => expect(writeText).toHaveBeenCalledWith("echo hello"));
    await waitFor(() => expect(copy.textContent).toBe("Copied"));

    fireEvent.click(screen.getByRole("combobox", { name: "Code language: Bash" }));
    fireEvent.change(await screen.findByRole("combobox", { name: "Search languages" }), {
      target: { value: "typescript" },
    });
    fireEvent.click(await screen.findByRole("option", { name: "TypeScript" }));
    expect(onChange).toHaveBeenLastCalledWith("```typescript title=Example\necho hello\n```");
  });
});
