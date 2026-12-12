import { NodeViewContent, NodeViewWrapper, type NodeViewProps } from "@tiptap/react";
import { createContext, use } from "react";

import { Button } from "../../../components/ui/button.tsx";
import { useCopyToClipboard } from "../../../hooks/useCopyToClipboard.ts";
import { useTheme } from "../../../hooks/useTheme.ts";
import { ComposerCodeBlockLanguagePicker } from "./ComposerCodeBlockLanguagePicker.tsx";
import { languageOfInfoString, withInfoStringLanguage } from "./composer-code-languages.ts";

export const ComposerCodeBlockDisabled = createContext(false);

export function ComposerCodeBlockNodeView({ node, editor, getPos, updateAttributes }: NodeViewProps) {
  const { resolvedTheme } = useTheme();
  const disabled = use(ComposerCodeBlockDisabled);
  const { copyToClipboard, isCopied } = useCopyToClipboard({ target: "code" });
  const info = typeof node.attrs.language === "string" ? node.attrs.language : "";
  const language = languageOfInfoString(info);

  const changeLanguage = (next: string) => {
    updateAttributes({ language: withInfoStringLanguage(info, next) });
    const position = getPos();
    if (typeof position === "number") {
      editor.chain().focus(position + 1 + node.content.size).run();
    }
  };

  return (
    <NodeViewWrapper
      className="chat-markdown-codeblock my-[0.65rem] overflow-hidden rounded-[var(--radius)] border border-border/70 bg-secondary leading-snug dark:border-transparent dark:bg-input/32"
      data-language={language || "text"}
    >
      <div className="chat-markdown-codeblock-header flex items-center justify-between gap-2 pt-1.5 pr-1.5 pb-0 pl-3 select-none"
        contentEditable={false}
      >
        <ComposerCodeBlockLanguagePicker
          language={language}
          theme={resolvedTheme}
          disabled={disabled}
          onChange={changeLanguage}
        />
        <Button
          type="button"
          variant="ghost"
          size="xs"
          onClick={() => copyToClipboard(node.textContent, undefined)}
        >
          {isCopied ? "Copied" : "Copy"}
        </Button>
      </div>
      <div className="chat-markdown-shiki">
        <pre className="max-w-full overflow-x-auto px-3 pt-1 pb-2">
          <NodeViewContent<"code">
            as="code"
            className="block min-h-[1lh] font-mono whitespace-pre-wrap text-inherit [overflow-wrap:anywhere]"
          />
        </pre>
      </div>
    </NodeViewWrapper>
  );
}
