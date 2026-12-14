// @vitest-environment jsdom
//
// The markdown renderer's security properties. The hand-written parser this
// replaced held them by construction (it never parsed HTML at all); the
// `react-markdown` pipeline holds them because `rehype-raw` is not in it and
// because the default URL transform strips dangerous schemes. Both are worth a
// test, because both are one plugin away from being lost.
import { createMemoryHistory, createRootRoute, createRouter, RouterProvider } from "@tanstack/react-router";
import { act, cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";

import { Markdown } from "../../src/app/components/Markdown.tsx";
import { ClientContext } from "../../src/app/client.ts";
import { anchoredToastManager } from "../../src/components/ui/anchoredCopyToast";
import { ToastProvider } from "../../src/components/ui/toast";
import type { ConversationClient } from "../../src/runtime/bootstrap.ts";

afterEach(() => { cleanup(); vi.restoreAllMocks(); vi.unstubAllGlobals(); vi.useRealTimers(); });

const attachmentId = `att_${"a".repeat(32)}`;
const attachment = { id: attachmentId, project_id: "prj_current", name: "photo.png", content_type: "image/png", size: 120, width: 800, height: 400 };
const attachmentClient = { http: { origin: "", apiBase: "/organizations/org_current/api/v2", csrfToken: "csrf" } } as ConversationClient;
const tableMarkdown = "| a | b |\n| - | - |\n| 1 | 2 |";

function cloudMarkdown(source: string, projectId = "prj_current") {
  return <ClientContext value={attachmentClient}><Markdown source={source} projectId={projectId} /></ClientContext>;
}

async function renderMarkdownWithToasts(source: string) {
  const routeTree = createRootRoute({
    component: () => <ToastProvider><Markdown source={source} /></ToastProvider>,
  });
  const router = createRouter({ routeTree, history: createMemoryHistory() });
  await router.load();
  return act(async () => render(<RouterProvider router={router} />));
}

describe("Markdown", () => {
  it("resolves an attachment in the current scope and opens its image preview", async () => {
    const fetch = vi.spyOn(globalThis, "fetch").mockResolvedValue(new Response(JSON.stringify(attachment)));
    render(cloudMarkdown(`![A photo](attachment:${attachmentId})`));
    const image = await screen.findByRole("button", { name: "Preview A photo" });
    expect(image.getAttribute("src")).toBe(`/organizations/org_current/api/v2/projects/prj_current/attachments/${attachmentId}`);
    expect(image.getAttribute("width")).toBe("800");
    expect(image.getAttribute("data-markdown-copy")).toBe(`![A photo](attachment:${attachmentId})`);
    expect(image.style.maxWidth).toBe("100%");
    expect(fetch.mock.calls[0]?.[0]).toBe(`/organizations/org_current/api/v2/projects/prj_current/attachments/${attachmentId}/metadata`);
    fireEvent.click(image);
    expect(screen.getByRole("dialog", { name: "Expanded image preview" })).toBeTruthy();
  });

  it("renders a non-image attachment with its stored name, size and download URL", async () => {
    vi.spyOn(globalThis, "fetch").mockResolvedValue(new Response(JSON.stringify({ ...attachment, name: "report.txt", content_type: "text/plain", width: 0, height: 0 })));
    render(cloudMarkdown(`[Report](attachment:${attachmentId})`));
    const link = await screen.findByTestId("issue-attachment-file");
    expect(link.textContent).toContain("report.txt");
    expect(link.textContent).toContain("KB");
    expect(link.getAttribute("download")).toBe("report.txt");
    expect(link.getAttribute("data-markdown-copy")).toBe(`[report.txt](attachment:${attachmentId})`);
    expect(link.getAttribute("href")).toBe(`/organizations/org_current/api/v2/projects/prj_current/attachments/${attachmentId}`);
  });

  it.each(["missing", "other project", "other id"])("renders %s attachments as unavailable with no byte URL", async (kind) => {
    const file = kind === "other project" ? { ...attachment, project_id: "prj_other" } : { ...attachment, id: `att_${"b".repeat(32)}` };
    const fetch = vi.spyOn(globalThis, "fetch").mockResolvedValue(new Response(JSON.stringify(file), { status: kind === "missing" ? 404 : 200 }));
    const { container } = render(cloudMarkdown(`![private](attachment:${attachmentId})`));
    await screen.findByTestId("attachment-unavailable");
    expect(container.querySelector("img, a")).toBeNull();
    expect(fetch).toHaveBeenCalledTimes(1);
    expect(fetch.mock.calls[0]?.[0]).toBe(`/organizations/org_current/api/v2/projects/prj_current/attachments/${attachmentId}/metadata`);
  });

  it("forgets a resolved image immediately when the project changes", async () => {
    const fetch = vi.spyOn(globalThis, "fetch").mockResolvedValue(new Response(JSON.stringify(attachment)));
    const { container, rerender } = render(cloudMarkdown(`![photo](attachment:${attachmentId})`));
    await screen.findByTestId("issue-attachment-image");
    fetch.mockImplementation(async () => new Response("{}", { status: 404 }));
    rerender(cloudMarkdown(`![photo](attachment:${attachmentId})`, "prj_other"));
    expect(container.querySelector("img")).toBeNull();
    await waitFor(() => expect(screen.getByTestId("attachment-unavailable")).toBeTruthy());
  });
  it("never renders raw HTML from a reply", () => {
    const { container } = render(
      <Markdown source={"<img src=x onerror=alert(1)> <script>alert(1)</script>"} />,
    );
    expect(container.querySelector("img")).toBeNull();
    expect(container.querySelector("script")).toBeNull();
    expect(container.textContent).toContain("<img src=x onerror=alert(1)>");
  });

  it.each([
    "javascript:alert(1)",
    "  javascript:alert(1)",
    "data:text/html,<script>",
    "vbscript:msgbox",
  ])("strips %s from a link", (href) => {
    const { container } = render(<Markdown source={`[click](${href})`} />);
    for (const anchor of container.querySelectorAll("a")) {
      const value = anchor.getAttribute("href") ?? "";
      expect(value).not.toMatch(/javascript|vbscript|^data:/i);
    }
  });

  it("keeps an http link and opens it out of the client", () => {
    const { container } = render(<Markdown source="[docs](https://example.test/x)" />);
    const anchor = container.querySelector("a");
    expect(anchor?.getAttribute("href")).toBe("https://example.test/x");
    expect(anchor?.getAttribute("rel")).toBe("noopener noreferrer");
    expect(anchor?.getAttribute("target")).toBe("_blank");
  });

  it("keeps a same-origin path so links back to Detent pages work", () => {
    const { container } = render(<Markdown source="[project](/projects/proj_1)" />);
    expect(container.querySelector("a")?.getAttribute("href")).toBe("/projects/proj_1");
  });

  // A `#` in a reply must not contend with the route for the one `h1`.
  it("demotes a reply's headings below the route's own", () => {
    const { container } = render(<Markdown source={"# Title\n\n## Section"} />);
    expect(container.querySelector("h1")).toBeNull();
    expect(container.querySelector("h2")?.textContent).toBe("Title");
    expect(container.querySelector("h3")?.textContent).toBe("Section");
  });

  it("renders a fenced block with the code chrome, its language and a copy action", async () => {
    await act(async () => { render(<Markdown source={"```go\nfunc main() {}\n```"} />); });
    const block = document.querySelector(".chat-markdown-codeblock");
    expect(block?.getAttribute("data-language")).toBe("go");
    expect(screen.getByLabelText("Language: go")).toBeTruthy();
    expect(screen.getByRole("button", { name: "Copy code" })).toBeTruthy();
    expect(screen.getByRole("toolbar", { name: "Code block actions" })).toBeTruthy();
  });

  it("shows anchored feedback when copying a rendered fence is denied", async () => {
    const code = "echo hello\n";
    const writeText = vi.fn().mockRejectedValue(new DOMException("Clipboard denied", "NotAllowedError"));
    vi.stubGlobal("navigator", { ...navigator, clipboard: { writeText } });
    await renderMarkdownWithToasts(`\`\`\`\n${code}\`\`\``);

    await act(async () => { fireEvent.click(screen.getByRole("button", { name: "Copy code" })); });
    expect(writeText).toHaveBeenCalledExactlyOnceWith(code);
    const toast = screen.getByText("Copy failed", { selector: "[data-slot=toast-title]" });
    expect(toast.closest("[data-slot=toast-viewport-anchored]")).toBeTruthy();
  });

  it("starts no feedback timer if a fence copy finishes after unmount", async ({ onTestFinished }) => {
    let completeWrite!: () => void;
    const pendingWrite = new Promise<void>((resolve) => { completeWrite = resolve; });
    onTestFinished(() => completeWrite());
    const writeText = vi.fn().mockReturnValue(pendingWrite);
    vi.stubGlobal("navigator", { ...navigator, clipboard: { writeText } });
    vi.useFakeTimers();
    const { unmount } = render(<Markdown source={"```\necho hello\n```"} />);

    fireEvent.click(screen.getByRole("button", { name: "Copy code" }));
    expect(writeText).toHaveBeenCalledExactlyOnceWith("echo hello\n");
    unmount();
    const scheduleTimeout = vi.spyOn(globalThis, "setTimeout");
    completeWrite();
    await pendingWrite;
    await Promise.resolve();
    expect(scheduleTimeout).not.toHaveBeenCalled();
  });

  // A reference the hub resolved is a link into Work, opened
  // in place; text with no resolved reference is left as text.
  it("links a resolved reference and leaves an unresolved one alone", () => {
    const { container } = render(
      <Markdown
        source="Blocked on #123, and maybe #999."
        references={[{ kind: "issue", id: "wi_1", label: "#123", url: "/work/i/wi_1" }]}
      />,
    );

    const link = container.querySelector("a");
    expect(link?.getAttribute("href")).toBe("/work/i/wi_1");
    expect(link?.textContent).toBe("#123");
    expect(container.textContent).toContain("#999");
    expect(container.querySelectorAll("a")).toHaveLength(1);
  });

  it("renders GitHub tables, which the reply format uses", () => {
    const { container } = render(<Markdown source={tableMarkdown} />);
    expect(container.querySelectorAll("table")).toHaveLength(1);
    expect(container.querySelectorAll("td")).toHaveLength(2);
  });

  describe.each([
    { format: "CSV", text: "a,b\n1,2" },
    { format: "Markdown", text: "| a | b |\n| --- | --- |\n| 1 | 2 |" },
  ])("copy table as $format", ({ format, text }) => {
    it.each([
      { error: undefined, message: "Copied" },
      { error: new DOMException("Clipboard denied", "NotAllowedError"), message: "Copy failed" },
    ])("announces $message at the menu trigger", async ({ error, message }) => {
      const writeText = vi.fn(async () => { if (error) throw error; });
      vi.stubGlobal("navigator", { ...navigator, clipboard: { writeText } });
      const showToast = vi.spyOn(anchoredToastManager, "add");
      const closeToast = vi.spyOn(anchoredToastManager, "close");
      const { unmount } = await renderMarkdownWithToasts(tableMarkdown);
      const trigger = screen.getByRole("button", { name: "Copy table" });

      fireEvent.click(trigger);
      const item = screen.getByRole("menuitem", { name: `Copy as ${format}` });
      await act(async () => { fireEvent.click(item); });

      expect(writeText).toHaveBeenCalledExactlyOnceWith(text);
      expect(trigger.getAttribute("aria-expanded")).toBe("false");
      expect(screen.getByRole("button", { name: "Copy table" })).toBe(trigger);
      expect(showToast).toHaveBeenCalledExactlyOnceWith(expect.objectContaining({
        positionerProps: { anchor: trigger },
        title: message,
      }));
      const toast = screen.getByText(message, { selector: "[data-slot=toast-title]" });
      expect(toast.closest("[data-slot=toast-viewport-anchored][aria-live=polite]")).toBeTruthy();

      unmount();
      expect(closeToast).toHaveBeenCalledExactlyOnceWith(showToast.mock.results[0]?.value);
    });
  });

  it.for([undefined, new DOMException("Clipboard denied", "NotAllowedError")])(
    "starts no table copy feedback after unmount (%s)",
    async (error, { onTestFinished }) => {
      let resolveWrite!: () => void;
      let rejectWrite!: (error: Error) => void;
      const pendingWrite = new Promise<void>((resolve, reject) => {
        resolveWrite = resolve;
        rejectWrite = reject;
      });
      onTestFinished(() => resolveWrite());
      const writeText = vi.fn(() => pendingWrite);
      vi.stubGlobal("navigator", { ...navigator, clipboard: { writeText } });
      const showToast = vi.spyOn(anchoredToastManager, "add");
      const { unmount } = await renderMarkdownWithToasts(tableMarkdown);
      fireEvent.click(screen.getByRole("button", { name: "Copy table" }));
      fireEvent.click(screen.getByRole("menuitem", { name: "Copy as CSV" }));
      expect(writeText).toHaveBeenCalledExactlyOnceWith("a,b\n1,2");

      unmount();
      const scheduleTimeout = vi.spyOn(globalThis, "setTimeout");
      const reportError = vi.spyOn(console, "error").mockImplementation(() => {});
      const settled = pendingWrite.catch(() => undefined);
      if (error) rejectWrite(error);
      else resolveWrite();
      await settled;

      expect(showToast).not.toHaveBeenCalled();
      expect(scheduleTimeout).not.toHaveBeenCalled();
      expect(reportError).not.toHaveBeenCalled();
    },
  );

  // The rest of GFM, which the hand-written renderer also carried: task lists,
  // strikethrough and autolinks.
  it("renders the rest of GFM", () => {
    const { container } = render(
      <Markdown source={"- [x] done\n- [ ] todo\n\n~~gone~~ and https://example.test/x"} />,
    );
    const boxes = container.querySelectorAll('input[type="checkbox"]');
    expect(boxes).toHaveLength(2);
    expect((boxes[0] as HTMLInputElement).checked).toBe(true);
    expect((boxes[1] as HTMLInputElement).checked).toBe(false);
    expect(container.querySelector("del")?.textContent).toBe("gone");
    expect(container.querySelector('a[href="https://example.test/x"]')).toBeTruthy();
  });

  it("renders a GitHub alert as the callout", () => {
    const { container } = render(
      <Markdown source={"> [!WARNING]\n> The lease is about to expire."} />,
    );
    expect(container.textContent).toContain("The lease is about to expire.");
    expect(container.textContent).not.toContain("[!WARNING]");
    expect(container.querySelector("[class*='alert'], [data-alert]")).toBeTruthy();
  });
});
