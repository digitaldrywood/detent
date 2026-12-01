// @vitest-environment jsdom
import { RegistryProvider } from "@effect/atom-react";
import { act, cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { createMemoryHistory, RouterProvider } from "@tanstack/react-router";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { startMockHub, type MockHub } from "../../dev/mock-hub.ts";
import { ClientContext } from "../../src/app/client.ts";
import { makeRouter } from "../../src/app/router.tsx";
import { clearBoardCache } from "../../src/app/work/lib/boardStore.ts";
import { loadBootstrap, makeClient, type ConversationClient } from "../../src/runtime/bootstrap.ts";
import { fetchEventStreamTransport } from "../../src/runtime/rpc/sse.ts";

let hub: MockHub | undefined;
let client: ConversationClient | undefined;

const httpWait = { timeout: 10_000 };

Object.defineProperty(globalThis, "scrollTo", { value: () => {}, writable: true });
if (typeof globalThis.ResizeObserver === "undefined") {
  globalThis.ResizeObserver = class {
    observe() {}
    unobserve() {}
    disconnect() {}
  } as unknown as typeof ResizeObserver;
}
if (typeof window.matchMedia !== "function") {
  Object.defineProperty(window, "matchMedia", {
    writable: true,
    value: () => ({
      matches: false,
      media: "",
      onchange: null,
      addListener: () => {},
      removeListener: () => {},
      addEventListener: () => {},
      removeEventListener: () => {},
      dispatchEvent: () => false,
    }),
  });
}

const nativeFetch = globalThis.fetch;

const sameRealmFetch: typeof globalThis.fetch = (input, init) => {
  const { signal: _abort, ...rest } = (init ?? {}) as RequestInit;
  return nativeFetch(input as string, rest);
};

beforeEach(() => {
  vi.stubGlobal("fetch", sameRealmFetch);
});

afterEach(async () => {
  cleanup();
  clearBoardCache();
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
  client?.handles.clear();
  client = undefined;
  await hub?.close();
  hub = undefined;
  document.title = "";
});

async function mountApp(initialPath: string) {
  hub = await startMockHub({ deltaDelayMs: 0, heartbeatMs: 5_000, coordinator: "hub", organization: "seeded", account: "write" });
  const bootstrap = await loadBootstrap(hub.url);
  client = makeClient({ origin: hub.url, bootstrap, transport: fetchEventStreamTransport(sameRealmFetch), fetch: sameRealmFetch, heartbeatTimeoutMs: 20_000 });
  const router = makeRouter(createMemoryHistory({ initialEntries: [initialPath] }));
  await router.load();
  await act(async () => {
    render(
      <RegistryProvider>
        <ClientContext.Provider value={client!}>
          <RouterProvider router={router} />
        </ClientContext.Provider>
      </RegistryProvider>,
    );
  });
  return { bootstrap, router };
}

describe("document.title across Hub routes", () => {
  it.each([
    ["/work", "Work · Mock organization · Detent"],
    ["/chat", "Chat · Mock organization · Detent"],
    ["/settings/general", "Settings · Mock organization · Detent"],
    ["/settings/runners", "Runners · Mock organization · Detent"],
    ["/fleet", "Runners · Mock organization · Detent"],
  ])("updates document.title for %s", async (route, expectedTitle) => {
    await mountApp(route);
    await waitFor(() => expect(document.title).toBe(expectedTitle), httpWait);
  });

  it("updates document.title on sidebar navigation and issue detail", async () => {
    const { router } = await mountApp("/work");
    await waitFor(() => expect(document.title).toBe("Work · Mock organization · Detent"), httpWait);
    fireEvent.click(await screen.findByTestId("nav-chat", {}, httpWait));
    await waitFor(() => expect(document.title).toBe("Chat · Mock organization · Detent"), httpWait);
    fireEvent.click(await screen.findByTestId("nav-work", {}, httpWait));
    await waitFor(() => expect(document.title).toBe("Work · Mock organization · Detent"), httpWait);

    const issues = (await (await fetch(`${hub!.url}${client!.http.apiBase}/projects/proj_alpha/work-items`)).json()) as {
      items: Array<{ work_item_id: string }>;
    };
    const issueId = issues.items[0]!.work_item_id;
    await act(async () => {
      await router.navigate({ to: `/work/i/${issueId}` as never });
    });
    await waitFor(() => expect(document.title).toMatch(/^Issue .+ · alpha · Detent$/), httpWait);
  });

  it("falls back to conversation detail title when /conversations?limit=100 omits it", async () => {
    hub = await startMockHub({ deltaDelayMs: 0, heartbeatMs: 5_000, coordinator: "hub", organization: "seeded", account: "write" });
    const bootstrap = await loadBootstrap(hub.url);
    const created = (await (
      await fetch(`${hub.url}${bootstrap.api_base}/projects/proj_alpha/conversations`, {
        method: "POST",
        headers: { "Content-Type": "application/json", "X-CSRF-Token": bootstrap.csrf_token },
        body: JSON.stringify({
          key: "hub-title-outside-list",
          title: "Beyond the first page",
          first_message: { key: "hub-title-first-message", text: "Show this conversation" },
        }),
      })
    ).json()) as { conversation: { id: string } };
    const conversationId = created.conversation.id;

    let omittedFromList = false;
    const interceptedFetch: typeof globalThis.fetch = async (input, init) => {
      const response = await sameRealmFetch(input, init);
      const url = new URL(String(input), hub!.url);
      if (url.pathname.endsWith("/conversations") && url.searchParams.get("limit") === "100") {
        const body = (await response.json()) as { conversations: Array<{ id: string }> };
        if (body.conversations.some((c) => c.id === conversationId)) {
          omittedFromList = true;
        }
        return Response.json({
          ...body,
          conversations: body.conversations.filter((c) => c.id !== conversationId),
        });
      }
      return response;
    };
    vi.stubGlobal("fetch", interceptedFetch);

    client = makeClient({ origin: hub.url, bootstrap, transport: fetchEventStreamTransport(sameRealmFetch), fetch: interceptedFetch, heartbeatTimeoutMs: 20_000 });
    const router = makeRouter(createMemoryHistory({ initialEntries: [`/chat/c/${conversationId}?project_id=proj_alpha`] }));
    await router.load();
    await act(async () => {
      render(
        <RegistryProvider>
          <ClientContext.Provider value={client!}>
            <RouterProvider router={router} />
          </ClientContext.Provider>
        </RegistryProvider>,
      );
    });

    await waitFor(() => expect(omittedFromList).toBe(true), httpWait);
    await waitFor(() => expect(document.title).toBe("Chat: Beyond the first page · alpha · Detent"), httpWait);
  });
});
