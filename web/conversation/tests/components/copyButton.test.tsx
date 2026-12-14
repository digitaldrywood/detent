import { createMemoryHistory, createRootRoute, createRouter, RouterProvider } from "@tanstack/react-router";
import { act, cleanup, fireEvent, render, screen } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";

import { CopyButton } from "../../src/components/CopyButton";
import { ANCHORED_COPY_TOAST_TIMEOUT_MS } from "../../src/components/ui/anchoredCopyToast";
import { AnchoredToastProvider } from "../../src/components/ui/toast";

const value = "example-private-value";

async function mount(buttonText?: string) {
  const routeTree = createRootRoute({
    component: () => (
      <AnchoredToastProvider>
        <CopyButton value={value} label="Copy access key" buttonText={buttonText} />
      </AnchoredToastProvider>
    ),
  });
  const router = createRouter({ routeTree, history: createMemoryHistory() });
  await router.load();
  vi.useFakeTimers();
  render(<RouterProvider router={router} />);
  return screen.getByRole("button", { name: "Copy access key" });
}

function mockClipboard() {
  const writeText = vi.fn<(value: string) => Promise<void>>();
  vi.stubGlobal("navigator", new Proxy(navigator, {
    get: (target, key) => key === "clipboard" ? { writeText } : Reflect.get(target, key, target),
  }));
  return writeText;
}

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
  vi.useRealTimers();
});

describe("CopyButton", () => {
  it("keeps the icon button focused and confirms only after the write succeeds", async ({ onTestFinished }) => {
    let completeWrite!: () => void;
    const pendingWrite = new Promise<void>((resolve) => { completeWrite = resolve; });
    onTestFinished(() => completeWrite());
    const writeText = mockClipboard().mockReturnValue(pendingWrite);
    const button = await mount();
    act(() => button.focus());
    expect(button.querySelector(".lucide-copy")).toBeTruthy();

    fireEvent.click(button);
    expect(writeText).toHaveBeenCalledWith(value);
    expect(button.querySelector(".lucide-check")).toBeNull();
    expect(screen.queryByText("Copied")).toBeNull();
    await act(async () => completeWrite());

    expect(button.querySelector(".lucide-check")).toBeTruthy();
    expect(screen.getByRole("region", { name: "Notifications" }).getAttribute("aria-live")).toBe("polite");
    expect(screen.getByText("Copied", { selector: "[data-slot=toast-title]" })).toBeTruthy();
    expect(screen.getByRole("button", { name: "Copy access key" })).toBe(document.activeElement);
    expect(document.body.textContent).not.toContain(value);

    await act(() => vi.advanceTimersByTimeAsync(ANCHORED_COPY_TOAST_TIMEOUT_MS));
    expect(button.querySelector(".lucide-copy")).toBeTruthy();
  });

  it.each([undefined, "Copy"])("reports a rejected write without exposing the value (%s)", async (buttonText) => {
    const writeText = mockClipboard().mockRejectedValue(new Error(value));
    const logError = vi.spyOn(console, "error").mockImplementation(() => {});
    const button = await mount(buttonText);
    await act(async () => { fireEvent.click(button); });

    expect(writeText).toHaveBeenCalledWith(value);
    expect(screen.queryByText("Copied")).toBeNull();
    expect(button.querySelector(".lucide-check")).toBeNull();
    expect(screen.getByRole("button", { name: "Copy access key" })).toBe(button);
    if (buttonText) {
      expect(button.textContent).toBe("Copy failed");
      expect(screen.getByText("Copy failed", { selector: "[aria-live=polite]" })).toBeTruthy();
    } else {
      expect(screen.getByText("Copy failed", { selector: "[data-slot=toast-title]" })).toBeTruthy();
    }
    expect(document.body.textContent).not.toContain(value);
    expect(logError).not.toHaveBeenCalled();

    await act(() => vi.advanceTimersByTimeAsync(2000));
    expect(screen.getByRole("button", { name: "Copy access key" })).toBe(button);
  });

  it("keeps adjacent labelled buttons distinct while both show a successful write", async () => {
    mockClipboard().mockResolvedValue(undefined);
    vi.useFakeTimers();
    render(<>
      <CopyButton value={value} label="Copy access key" buttonText="Copy" />
      <CopyButton value="example-command" label="Copy command" buttonText="Copy" />
    </>);
    const key = screen.getByRole("button", { name: "Copy access key" });
    const command = screen.getByRole("button", { name: "Copy command" });
    await act(async () => { fireEvent.click(key); fireEvent.click(command); });
    expect(screen.getByRole("button", { name: "Copy access key" })).toBe(key);
    expect(screen.getByRole("button", { name: "Copy command" })).toBe(command);
    expect(key.textContent).toBe("Copied");
    expect(command.textContent).toBe("Copied");
    expect(screen.getAllByText("Copied", { selector: "[aria-live=polite]" })).toHaveLength(2);
    await act(() => vi.advanceTimersByTimeAsync(2000));
    expect(key.textContent).toBe("Copy");
    expect(command.textContent).toBe("Copy");
  });

  it("resets feedback when the value changes during or after a write and keeps focus", async ({ onTestFinished }) => {
    let completeWrite!: () => void;
    const pendingWrite = new Promise<void>((resolve) => { completeWrite = resolve; });
    onTestFinished(() => completeWrite());
    const writeText = mockClipboard().mockReturnValueOnce(pendingWrite).mockResolvedValue(undefined);
    const onCopy = vi.fn();
    const copyButton = (text: string) => <CopyButton value={text} label="Copy command" buttonText="Copy" onCopy={onCopy} />;
    const { rerender } = render(copyButton("first command"));
    const button = screen.getByRole("button", { name: "Copy command" });
    act(() => button.focus());
    fireEvent.click(button);
    expect(writeText).toHaveBeenCalledExactlyOnceWith("first command");

    rerender(copyButton("second command"));
    await act(async () => completeWrite());
    expect(onCopy).not.toHaveBeenCalled();
    expect(screen.queryByText("Copied")).toBeNull();
    expect(screen.getByRole("button", { name: "Copy command" })).toBe(button);
    expect(document.activeElement).toBe(button);

    await act(async () => { fireEvent.click(button); });
    expect(writeText).toHaveBeenLastCalledWith("second command");
    expect(onCopy).toHaveBeenCalledOnce();
    expect(button.textContent).toBe("Copied");

    rerender(copyButton("third command"));
    expect(screen.queryByText("Copied")).toBeNull();
    expect(screen.getByRole("button", { name: "Copy command" })).toBe(button);
    expect(button.textContent).toBe("Copy");
    expect(document.activeElement).toBe(button);
  });
});
